package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

const fakeAppStatus = `{"type":"RECEIVER_STATUS","status":{"applications":[{"appId":"CC1AD845","transportId":"session-1","sessionId":"receiver-session"}],"volume":{"level":0.6,"muted":false}}}`
const fakePausedStatus = `{"type":"MEDIA_STATUS","status":[{"mediaSessionId":3,"playerState":"PAUSED","currentTime":18,"media":{"contentId":"http://192.168.1.5/video.mp4","duration":123}}]}`

func fakeReceiver(t *testing.T) (*receiver, net.Conn) {
	t.Helper()
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close() })
	r := &receiver{changed: make(chan struct{}), commandGate: make(chan struct{}, 1)}
	r.wire = newCastTransport(local, r.onMessage)
	t.Cleanup(r.wire.close)
	r.onMessage(rootReceiver, receiverNS, []byte(fakeAppStatus))
	if err := remote.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return r, remote
}

func expectCastCommand(t *testing.T, remote net.Conn, namespace, name string) row {
	t.Helper()
	frame, err := readCastFrame(remote)
	if err != nil {
		t.Fatal(err)
	}
	var request row
	if err := json.Unmarshal([]byte(frame.GetPayloadUtf8()), &request); err != nil {
		t.Fatal(err)
	}
	if frame.GetNamespace() != namespace || request["type"] != name {
		t.Fatalf("received %s %v, want %s %s", frame.GetNamespace(), request, namespace, name)
	}
	return request
}

func receiverFrame(t *testing.T, remote net.Conn, from, to, namespace, body string) {
	t.Helper()
	frame, err := castFrame(from, to, namespace, body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Write(frame); err != nil {
		t.Fatal(err)
	}
}

func TestPlayAcceptsBroadcastAndPreservesLoadOptions(t *testing.T) {
	r, remote := fakeReceiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	opt, err := parseOptions([]string{
		"play", "--id=living", "--url=http://192.168.1.5/video.m3u8?cast=2", "--title=-Pilot",
		"--seconds=42.75", "--subtitles=http://192.168.1.5/dialog.vtt", "--subtitles-lang=en",
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := r.command(ctx, opt); done <- err }()
	expectCastCommand(t, remote, connectionNS, "CONNECT")
	load := expectCastCommand(t, remote, mediaNS, "LOAD")
	media := load["media"].(map[string]any)
	tags := media["metadata"].(map[string]any)
	track := media["tracks"].([]any)[0].(map[string]any)
	if load["currentTime"] != 42.75 || load["autoplay"] != true || media["streamType"] != "BUFFERED" ||
		media["contentType"] != "application/vnd.apple.mpegurl" || tags["title"] != "-Pilot" ||
		track["language"] != "en" || track["trackContentType"] != "text/vtt" {
		t.Fatalf("incorrect LOAD payload: %v", load)
	}
	receiverFrame(t, remote, "session-1", "*", mediaNS, `{"type":"MEDIA_STATUS","requestId":0,"status":[{"mediaSessionId":8,"playerState":"BUFFERING","media":{"contentId":"http://192.168.1.5/video.m3u8?cast=2"}}]}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestColdLaunchAcceptsReceiverStatusBroadcast(t *testing.T) {
	r, remote := fakeReceiver(t)
	r.onMessage(rootReceiver, receiverNS, []byte(`{"type":"RECEIVER_STATUS","status":{}}`))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := r.defaultApp(ctx); done <- err }()
	launch := expectCastCommand(t, remote, receiverNS, "LAUNCH")
	if launch["appId"] != defaultMediaReceiver {
		t.Fatalf("incorrect LAUNCH payload: %v", launch)
	}
	receiverFrame(t, remote, rootReceiver, "*", receiverNS, fakeAppStatus)
	expectCastCommand(t, remote, connectionNS, "CONNECT")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPausedSeekCanSucceedWithoutAReply(t *testing.T) {
	r, remote := fakeReceiver(t)
	r.onMessage("session-1", mediaNS, []byte(fakePausedStatus))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	opts := options{command: "seek", seconds: 24.125, answerWait: 1, timeout: 3}
	done := make(chan row, 1)
	go func() {
		payload, err := r.command(ctx, opts)
		if err != nil {
			payload = row{"error": err.Error()}
		}
		done <- payload
	}()
	expectCastCommand(t, remote, connectionNS, "CONNECT")
	seek := expectCastCommand(t, remote, mediaNS, "SEEK")
	if seek["currentTime"] != 24.125 || seek["resumeState"] != "PLAYBACK_PAUSE" || seek["mediaSessionId"] != 3.0 {
		t.Fatalf("incorrect seek: %v", seek)
	}
	if response := <-done; response["ok"] != true || response["answered"] != false {
		t.Fatalf("missing acknowledgement should not discard a sent seek: %v", response)
	}
}

func TestWatchPublishesStateChangeBeforeNextPoll(t *testing.T) {
	r, remote := fakeReceiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	status := make(chan row, 4)
	done := make(chan error, 1)
	go func() {
		done <- r.watch(ctx, options{interval: 30}, func(row row) { status <- row })
	}()
	query := expectCastCommand(t, remote, receiverNS, "GET_STATUS")
	rootResponse := fmt.Sprintf(`{"type":"RECEIVER_STATUS","requestId":%v,"status":{"applications":[{"appId":"CC1AD845","transportId":"session-1","sessionId":"receiver-session"}]}}`, query["requestId"])
	receiverFrame(t, remote, rootReceiver, castSender, receiverNS, rootResponse)
	expectCastCommand(t, remote, connectionNS, "CONNECT")
	query = expectCastCommand(t, remote, mediaNS, "GET_STATUS")
	mediaResponse := fmt.Sprintf(`{"type":"MEDIA_STATUS","requestId":%v,"status":[{"mediaSessionId":3,"playerState":"BUFFERING","media":{"contentId":"http://192.168.1.5/video.mp4"}}]}`, query["requestId"])
	receiverFrame(t, remote, "session-1", castSender, mediaNS, mediaResponse)
	if first := <-status; first["state"] != "BUFFERING" {
		t.Fatalf("initial status: %v", first)
	}
	receiverFrame(t, remote, "session-1", "*", mediaNS, `{"type":"MEDIA_STATUS","status":[{"mediaSessionId":3,"playerState":"PLAYING","currentTime":10}]}`)
	select {
	case update := <-status:
		if update["state"] != "PLAYING" || update["content_id"] != "http://192.168.1.5/video.mp4" {
			t.Fatalf("status update did not retain the media: %v", update)
		}
	case <-ctx.Done():
		t.Fatal("state change did not wake the watch")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestServeCancelsRequestsWithoutBlockingPing(t *testing.T) {
	in, input := io.Pipe()
	out, output := io.Pipe()
	t.Cleanup(func() { _ = input.Close(); _ = out.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer output.Close()
		serve(in, output, func(ctx context.Context, _ []string, emit func(row)) error {
			emit(row{"state": "BUFFERING"})
			<-ctx.Done()
			return ctx.Err()
		}, func(string) {})
	}()
	reader := bufio.NewReader(out)
	next := func() row {
		t.Helper()
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var value row
		if err := json.Unmarshal(line, &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	fmt.Fprintln(input, `{"rid":12,"argv":["watch"]}`)
	if row := next(); row["rid"] != 12.0 || row["state"] != "BUFFERING" {
		t.Fatalf("incorrect watch framing: %v", row)
	}
	fmt.Fprintln(input, `{"ping":31}`)
	if row := next(); row["pong"] != 31.0 {
		t.Fatalf("incorrect ping response: %v", row)
	}
	fmt.Fprintln(input, `{"cancel":12}`)
	if row := next(); row["rid"] != 12.0 || row["end"] != true || row["code"] != 0.0 {
		t.Fatalf("incorrect cancellation: %v", row)
	}
	_ = input.Close()
	<-done
}

func TestSubtitlesReloadWhenOffsetChanges(t *testing.T) {
	r, remote := fakeReceiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	const subtitle = "http://192.168.1.5/sub.vtt?offset=24.000"
	media := mediaStatus{
		State: "PAUSED",
		Media: &mediaInfo{
			URL:    "http://192.168.1.5/video.mp4",
			Tracks: []track{{ID: 1, URL: "http://192.168.1.5/sub.vtt?offset=0.000"}},
		},
		ActiveTracks: []int{1},
	}
	done := make(chan error, 1)
	go func() {
		done <- r.setSubtitles(ctx, application{Transport: "session-1"}, media,
			options{subtitles: subtitle, language: "en"}, nil)
	}()
	load := expectCastCommand(t, remote, mediaNS, "LOAD")
	loadedTrack := load["media"].(map[string]any)["tracks"].([]any)[0].(map[string]any)
	if loadedTrack["trackContentId"] != subtitle || load["autoplay"] != false {
		t.Fatalf("LOAD did not preserve pause with shifted subtitles: %v", load)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
