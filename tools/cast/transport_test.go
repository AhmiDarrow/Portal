package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"
)

func TestCastTLSConnect(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute),
		NotAfter: time.Now().Add(time.Minute),
	}
	der, err := x509.CreateCertificate(rand.Reader, &cert, &cert, public, private)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			server <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		message, err := readCastFrame(conn)
		if err == nil && (message.GetDestinationId() != rootReceiver ||
			message.GetNamespace() != connectionNS || message.GetPayloadUtf8() != `{"type":"CONNECT"}`) {
			err = fmt.Errorf("unexpected CONNECT message: %v", message)
		}
		server <- err
	}()
	addr := listener.Addr().(*net.TCPAddr)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client, err := dialCast(ctx, device{Host: addr.IP.String(), Port: addr.Port}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.close()
	if err := <-server; err != nil {
		t.Fatal(err)
	}
}

func TestCastCorrelatesOnlyDirectedReplies(t *testing.T) {
	sender, receiver := net.Pipe()
	defer receiver.Close()
	_ = receiver.SetDeadline(time.Now().Add(time.Second))
	events := make(chan string, 4)
	client := newCastTransport(sender, func(_, _ string, body []byte) { events <- string(body) })
	defer client.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	request := row{"type": "GET_STATUS"}
	result := make(chan row, 1)
	failed := make(chan error, 1)
	go func() {
		response, err := client.request(ctx, "app-7", mediaNS, request)
		result <- response
		failed <- err
	}()
	message, err := readCastFrame(receiver)
	if err != nil {
		t.Fatal(err)
	}
	var payload row
	if err := json.Unmarshal([]byte(message.GetPayloadUtf8()), &payload); err != nil {
		t.Fatal(err)
	}
	if message.GetSourceId() != castSender || message.GetDestinationId() != "app-7" ||
		message.GetNamespace() != mediaNS || payload["type"] != "GET_STATUS" {
		t.Fatalf("unexpected request: %v", message)
	}
	id, ok := payload["requestId"].(float64)
	if !ok || id < 1 {
		t.Fatalf("invalid request ID: %v", payload)
	}
	for _, candidate := range []struct{ source, destination, namespace, kind string }{
		{"app-6", castSender, mediaNS, "WRONG_SOURCE"},
		{"app-7", castSender, receiverNS, "WRONG_NAMESPACE"},
		{"app-7", "*", mediaNS, "BROADCAST"},
		{"app-7", castSender, mediaNS, "MEDIA_STATUS"},
	} {
		body := fmt.Sprintf(`{"type":%q,"requestId":%.0f}`, candidate.kind, id)
		frame, err := castFrame(candidate.source, candidate.destination, candidate.namespace, body)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = receiver.Write(frame); err != nil {
			t.Fatal(err)
		}
	}
	response := <-result
	if err := <-failed; err != nil {
		t.Fatal(err)
	}
	if response["type"] != "MEDIA_STATUS" {
		t.Fatalf("accepted a different reply: %v", response)
	}
	if len(events) != 4 {
		t.Fatalf("want all status events before request completion, got %d", len(events))
	}
	if _, modified := request["requestId"]; modified {
		t.Fatal("request mutated caller's payload")
	}
}

func TestCastBeginRequestReturnsBeforeReply(t *testing.T) {
	sender, receiver := net.Pipe()
	defer receiver.Close()
	_ = receiver.SetDeadline(time.Now().Add(time.Second))
	client := newCastTransport(sender, nil)
	defer client.close()
	read := make(chan error, 1)
	go func() {
		_, err := readCastFrame(receiver)
		read <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	reply, unregister, err := client.beginRequest(ctx, rootReceiver, receiverNS, row{"type": "GET_STATUS"})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-read; err != nil {
		t.Fatal(err)
	}
	select {
	case <-reply:
		t.Fatal("request produced a reply without a matching frame")
	default:
	}
	unregister()
	unregister()
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.pending) != 0 {
		t.Fatal("unregistered request remained pending")
	}
}

func TestCastHeartbeatAndFrameBound(t *testing.T) {
	sender, receiver := net.Pipe()
	defer receiver.Close()
	_ = receiver.SetDeadline(time.Now().Add(time.Second))
	client := newCastTransport(sender, nil)
	defer client.close()
	frame, err := castFrame(rootReceiver, castSender, heartbeatNS, `{"type":"PING"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.Write(frame); err != nil {
		t.Fatal(err)
	}
	pong, err := readCastFrame(receiver)
	if err != nil {
		t.Fatal(err)
	}
	if pong.GetNamespace() != heartbeatNS || pong.GetDestinationId() != rootReceiver || pong.GetPayloadUtf8() != `{"type":"PONG"}` {
		t.Fatalf("unexpected heartbeat reply: %v", pong)
	}
	var invalid [4]byte
	binary.BigEndian.PutUint32(invalid[:], maxCastFrame+1)
	if _, err := receiver.Write(invalid[:]); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.done:
	case <-time.After(time.Second):
		t.Fatal("transport waited for an oversized message body")
	}
	if _, err := readCastFrame(bytes.NewReader([]byte{0, 0, 0, 4, 1})); err == nil {
		t.Fatal("accepted a truncated frame")
	}
}

func TestCastMatchesBroadcastCommandAcknowledgement(t *testing.T) {
	sender, device := net.Pipe()
	defer device.Close()
	_ = device.SetDeadline(time.Now().Add(time.Second))
	client := newCastTransport(sender, nil)
	defer client.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result := make(chan row, 1)
	go func() {
		payload, _ := client.request(ctx, "app-7", mediaNS, row{"type": "PAUSE"})
		result <- payload
	}()
	request := expectCastCommand(t, device, mediaNS, "PAUSE")
	for _, id := range []any{0, request["requestId"]} {
		body := fmt.Sprintf(`{"type":"MEDIA_STATUS","requestId":%v}`, id)
		frame, err := castFrame("app-7", "*", mediaNS, body)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := device.Write(frame); err != nil {
			t.Fatal(err)
		}
	}
	if reply := <-result; reply["requestId"] != request["requestId"] {
		t.Fatalf("broadcast did not acknowledge the exact command: %v", reply)
	}
}

func TestCastSeparatesResponseDeadlineFromBlockedWrite(t *testing.T) {
	sender, receiver := net.Pipe()
	defer receiver.Close()
	_ = receiver.SetDeadline(time.Now().Add(time.Second))
	client := newCastTransport(sender, nil)
	defer client.close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := client.request(ctx, rootReceiver, receiverNS, row{"type": "GET_STATUS"})
		result <- err
	}()
	if _, err := readCastFrame(receiver); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want response deadline, got %v", err)
	}
	select {
	case <-client.done:
		t.Fatal("a response deadline closed the session")
	default:
	}
	writeDeadline, stopWrite := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stopWrite()
	_, err := client.request(writeDeadline, rootReceiver, receiverNS, row{"type": "GET_STATUS"})
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked write was misreported as response deadline: %v", err)
	}
}
