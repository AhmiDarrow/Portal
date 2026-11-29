package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultMediaReceiver = "CC1AD845"

type volumeStatus struct {
	Level *float64 `json:"level"`
	Muted *bool    `json:"muted"`
}

type application struct {
	ID        string `json:"appId"`
	Transport string `json:"transportId"`
	Session   string `json:"sessionId"`
}

type track struct {
	ID       int    `json:"trackId"`
	URL      string `json:"trackContentId"`
	Language string `json:"language"`
}

type mediaInfo struct {
	URL      string   `json:"contentId"`
	Duration *float64 `json:"duration"`
	Tracks   []track  `json:"tracks"`
	Metadata struct {
		Title  string `json:"title"`
		Images []struct {
			URL string `json:"url"`
		} `json:"images"`
	} `json:"metadata"`
}

type mediaStatus struct {
	Session      int        `json:"mediaSessionId"`
	State        string     `json:"playerState"`
	IdleReason   string     `json:"idleReason"`
	Position     *float64   `json:"currentTime"`
	Rate         *float64   `json:"playbackRate"`
	Media        *mediaInfo `json:"media"`
	ActiveTracks []int      `json:"activeTrackIds"`
	updated      time.Time
	revision     uint64
}

func (m mediaStatus) position() *float64 {
	if m.Position == nil {
		return nil
	}
	position := *m.Position
	if m.State == "PLAYING" {
		rate := 1.0
		if m.Rate != nil {
			rate = *m.Rate
		}
		position += time.Since(m.updated).Seconds() * rate
	}
	if m.Media != nil && m.Media.Duration != nil {
		position = min(position, *m.Media.Duration)
	}
	position = math.Round(max(position, 0)*1000) / 1000
	return &position
}

type receiver struct {
	wire         *transport
	commandGate  chan struct{}
	channelMu    sync.Mutex
	connectedApp application

	mu       sync.Mutex
	app      application
	volume   volumeStatus
	media    mediaStatus
	revision uint64
	changed  chan struct{}
}

func openReceiver(ctx context.Context, d device) (*receiver, error) {
	r := &receiver{changed: make(chan struct{}), commandGate: make(chan struct{}, 1)}
	wire, err := dialCast(ctx, d, r.onMessage)
	if err != nil {
		return nil, err
	}
	r.wire = wire
	if err := r.refreshReceiver(ctx); err != nil {
		wire.close()
		return nil, err
	}
	return r, nil
}

func (r *receiver) onMessage(source, namespace string, body []byte) {
	var message struct {
		Type   string          `json:"type"`
		Status json.RawMessage `json:"status"`
	}
	if json.Unmarshal(body, &message) != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case source == rootReceiver && namespace == receiverNS && message.Type == "RECEIVER_STATUS":
		var status struct {
			Apps   []application `json:"applications"`
			Volume volumeStatus  `json:"volume"`
		}
		if json.Unmarshal(message.Status, &status) != nil {
			return
		}
		app := application{}
		if len(status.Apps) > 0 {
			app = status.Apps[0]
		}
		changed := app != r.app || valueOf(r.volume.Level) != valueOf(status.Volume.Level) ||
			valueOf(r.volume.Muted) != valueOf(status.Volume.Muted)
		if app.Transport != r.app.Transport || app.Session != r.app.Session {
			r.media = mediaStatus{}
		}
		r.app, r.volume = app, status.Volume
		if changed {
			r.signal()
		}
	case source != "" && r.app.Transport == source && namespace == mediaNS && message.Type == "MEDIA_STATUS":
		var status []mediaStatus
		if json.Unmarshal(message.Status, &status) != nil {
			return
		}
		next := mediaStatus{}
		if len(status) > 0 {
			next = status[0]
			next.updated = time.Now()
			r.revision++
			next.revision = r.revision
			if next.Session == r.media.Session {
				if next.Media == nil {
					next.Media = r.media.Media
				}
				if next.ActiveTracks == nil {
					next.ActiveTracks = r.media.ActiveTracks
				}
				if next.State == "" {
					next.State = r.media.State
				}
				if next.Position == nil {
					next.Position = r.media.position()
				}
				if next.Rate == nil {
					next.Rate = r.media.Rate
				}
			}
		}
		changed := next.Session != r.media.Session || next.State != r.media.State ||
			next.IdleReason != r.media.IdleReason || contentID(next) != contentID(r.media)
		r.media = next
		if changed {
			r.signal()
		}
	case namespace == connectionNS && message.Type == "CLOSE" && source == r.app.Transport:
		r.app, r.media = application{}, mediaStatus{}
		r.signal()
	}
}

func (r *receiver) signal() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func contentID(media mediaStatus) string {
	if media.Media != nil {
		return media.Media.URL
	}
	return ""
}

func valueOf[T comparable](value *T) any {
	if value == nil {
		return nil
	}
	return *value
}

func textOrNull(text string) any {
	if text == "" || text == "UNKNOWN" {
		return nil
	}
	return text
}

func (r *receiver) snapshot() (application, mediaStatus, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.app, r.media, r.changed
}

func (r *receiver) statusRow() (row, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var duration *float64
	if r.media.Media != nil {
		duration = r.media.Media.Duration
	}
	state := r.media.State
	if state == "UNKNOWN" {
		state = ""
	}
	return row{
		"ok": true, "app": textOrNull(r.app.ID), "state": state, "idle_reason": textOrNull(r.media.IdleReason),
		"current_time": r.media.position(), "duration": duration, "content_id": textOrNull(contentID(r.media)),
		"volume": r.volume.Level, "muted": r.volume.Muted,
	}, r.changed
}

func (r *receiver) request(ctx context.Context, destination, namespace string, content row) error {
	reply, err := r.wire.request(ctx, destination, namespace, content)
	if err != nil {
		return err
	}
	return replyError(reply)
}

func (r *receiver) refreshReceiver(ctx context.Context) error {
	return r.request(ctx, rootReceiver, receiverNS, row{"type": "GET_STATUS"})
}

func (r *receiver) openChannel(ctx context.Context, app application) error {
	r.channelMu.Lock()
	defer r.channelMu.Unlock()
	if app.Transport == "" {
		return badRequest("Nothing is playing on that TV.")
	}
	if r.connectedApp == app {
		return nil
	}
	if err := r.wire.send(ctx, app.Transport, connectionNS, row{"type": "CONNECT", "origin": row{}}); err != nil {
		return err
	}
	r.connectedApp = app
	return nil
}

func (r *receiver) refreshMedia(ctx context.Context) error {
	app, _, _ := r.snapshot()
	if app.Transport == "" {
		return nil
	}
	if err := r.openChannel(ctx, app); err != nil {
		return err
	}
	return r.request(ctx, app.Transport, mediaNS, row{"type": "GET_STATUS"})
}

func (r *receiver) watch(ctx context.Context, opt options, emit func(row)) error {
	if opt.lifetime > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, seconds(opt.lifetime, .1, 86400))
		defer cancel()
	}
	interval := seconds(opt.interval, 1, 60)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	poll := func() {
		refresh, cancel := context.WithTimeout(ctx, min(interval, 2*time.Second))
		defer cancel()
		_ = r.refreshReceiver(refresh)
		_ = r.refreshMedia(refresh)
	}
	poll()
	for {
		value, changed := r.statusRow()
		if ctx.Err() != nil {
			return nil
		}
		emit(value)
		next := time.Now().Add(time.Second)
		select {
		case <-ctx.Done():
			return nil
		case <-r.wire.done:
			return errors.New("receiver disconnected")
		case <-changed:
			// Coalesce receiver state bursts while waking ahead of the next poll.
			timer := time.NewTimer(time.Until(next))
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-r.wire.done:
				timer.Stop()
				return errors.New("receiver disconnected")
			case <-timer.C:
			}
		case <-ticker.C:
			poll()
		}
	}
}

func (r *receiver) defaultApp(ctx context.Context) (application, error) {
	app, _, _ := r.snapshot()
	if app.ID == defaultMediaReceiver && app.Transport != "" {
		return app, r.openChannel(ctx, app)
	}
	reply, unregister, err := r.wire.beginRequest(ctx, rootReceiver, receiverNS, row{"type": "LAUNCH", "appId": defaultMediaReceiver})
	if err != nil {
		return application{}, err
	}
	defer unregister()
	for {
		app, _, changed := r.snapshot()
		if app.ID == defaultMediaReceiver && app.Transport != "" {
			return app, r.openChannel(ctx, app)
		}
		select {
		case <-ctx.Done():
			return application{}, ctx.Err()
		case <-r.wire.done:
			return application{}, errors.New("receiver disconnected")
		case <-changed:
		case response := <-reply:
			if err := replyError(response); err != nil {
				return application{}, err
			}
			reply = nil
		}
	}
}

func mediaPath(address string) string {
	path, _, _ := strings.Cut(address, "?")
	path, _, _ = strings.Cut(path, "#")
	return path
}

func mediaType(address string) string {
	path := strings.ToLower(mediaPath(address))
	switch {
	case strings.HasSuffix(path, ".mp4"), strings.HasSuffix(path, ".m4v"):
		return "video/mp4"
	case strings.HasSuffix(path, ".webm"):
		return "video/webm"
	case strings.HasSuffix(path, ".mp3"):
		return "audio/mpeg"
	default:
		return "application/vnd.apple.mpegurl"
	}
}

func loadCommand(opt options, autoplay bool) row {
	metadata := row{"metadataType": 0}
	if opt.title != "" {
		metadata["title"] = opt.title
	}
	if opt.thumb != "" {
		metadata["images"] = []row{{"url": opt.thumb}}
	}
	media := row{"contentId": opt.address, "contentType": mediaType(opt.address), "streamType": "BUFFERED", "metadata": metadata}
	request := row{"type": "LOAD", "media": media, "autoplay": autoplay}
	if opt.seconds >= 0 {
		request["currentTime"] = opt.seconds
	}
	if opt.subtitles != "" {
		language := strings.TrimSpace(opt.language)
		if language == "" {
			language = "und"
		}
		media["tracks"] = []row{{"type": "TEXT", "subtype": "SUBTITLES", "trackId": 1, "trackContentId": opt.subtitles, "trackContentType": "text/vtt", "language": language}}
		request["activeTrackIds"] = []int{1}
	}
	return request
}

func (r *receiver) play(ctx context.Context, opt options) error {
	app, err := r.defaultApp(ctx)
	if err != nil {
		return err
	}
	_, previous, _ := r.snapshot()
	reply, unregister, err := r.wire.beginRequest(ctx, app.Transport, mediaNS, loadCommand(opt, true))
	if err != nil {
		return err
	}
	defer unregister()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, media, changed := r.snapshot()
		id := contentID(media)
		if media.revision > previous.revision && media.State == "IDLE" && (media.IdleReason == "ERROR" || media.IdleReason == "CANCELLED") &&
			id != "" && mediaPath(id) == mediaPath(opt.address) {
			return commandError{"unavailable", "The TV did not start playback."}
		}
		if media.revision > previous.revision && (media.State == "PLAYING" || media.State == "BUFFERING") &&
			(id == opt.address || (media.Session != 0 && media.Session != previous.Session)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.wire.done:
			return errors.New("receiver disconnected")
		case <-changed:
		case response := <-reply:
			if err := replyError(response); err != nil {
				return err
			}
			reply = nil
		case <-ticker.C:
			poll, cancel := context.WithTimeout(ctx, 450*time.Millisecond)
			_ = r.refreshMedia(poll)
			cancel()
		}
	}
}

func (r *receiver) command(ctx context.Context, opt options) (row, error) {
	select {
	case r.commandGate <- struct{}{}:
		defer func() { <-r.commandGate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ok := row{"ok": true}
	switch opt.command {
	case "play":
		return ok, r.play(ctx, opt)
	case "volume":
		volume, err := volumeCommand(opt)
		if err != nil {
			return nil, err
		}
		return ok, r.request(ctx, rootReceiver, receiverNS, volume)
	case "status":
		_ = r.refreshReceiver(ctx)
		_ = r.refreshMedia(ctx)
		value, _ := r.statusRow()
		return value, ctx.Err()
	}

	app, media, _ := r.snapshot()
	if opt.command == "stop" {
		if app.Session == "" {
			return ok, nil
		}
		return ok, r.request(ctx, rootReceiver, receiverNS, row{"type": "STOP", "sessionId": app.Session})
	}
	if media.Session == 0 || opt.command == "subtitles" {
		if err := r.refreshMedia(ctx); err != nil {
			return nil, err
		}
		app, media, _ = r.snapshot()
	}
	if media.Session == 0 {
		return nil, badRequest("Nothing is playing on that TV.")
	}
	if err := r.openChannel(ctx, app); err != nil {
		return nil, err
	}
	send := func(ctx context.Context, data row) error {
		data["mediaSessionId"] = media.Session
		return r.request(ctx, app.Transport, mediaNS, data)
	}
	switch opt.command {
	case "pause":
		return ok, send(ctx, row{"type": "PAUSE"})
	case "resume":
		return ok, send(ctx, row{"type": "PLAY"})
	case "seek":
		if media.Media != nil && media.Media.Duration == nil &&
			strings.HasSuffix(strings.ToLower(mediaPath(media.Media.URL)), ".m3u8") {
			reload := reloadOptions(media)
			reload.seconds = opt.seconds
			current, _ := activeTrack(media)
			reload.subtitles, reload.language = current.URL, current.Language
			return ok, r.wire.send(ctx, app.Transport, mediaNS, loadCommand(reload, media.State != "PAUSED"))
		}
		wait := opt.answerWait
		if wait <= 0 {
			wait = opt.timeout
		}
		answer, cancel := context.WithTimeout(ctx, seconds(wait, 1, 120))
		defer cancel()
		resume := "PLAYBACK_START"
		if media.State == "PAUSED" {
			resume = "PLAYBACK_PAUSE"
		}
		err := send(answer, row{"type": "SEEK", "currentTime": opt.seconds, "resumeState": resume})
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return row{"ok": true, "answered": false}, nil
		}
		return row{"ok": true, "answered": err == nil}, err
	case "subtitles":
		return ok, r.setSubtitles(ctx, app, media, opt, send)
	}
	return nil, badRequest("Unknown Cast command.")
}

func volumeCommand(opt options) (row, error) {
	volume := row{}
	if opt.level != "" {
		level, err := strconv.ParseFloat(opt.level, 64)
		if err != nil || math.IsNaN(level) || math.IsInf(level, 0) {
			return nil, badRequest("Invalid volume level.")
		}
		volume["level"] = max(0, min(level, 1))
	}
	if opt.muted != "" {
		if opt.muted != "true" && opt.muted != "false" {
			return nil, badRequest("Invalid mute setting.")
		}
		volume["muted"] = opt.muted == "true"
	}
	if len(volume) == 0 {
		return nil, badRequest("A volume or mute setting is required.")
	}
	return row{"type": "SET_VOLUME", "volume": volume}, nil
}

func activeTrack(media mediaStatus) (track, bool) {
	if media.Media != nil {
		for _, track := range media.Media.Tracks {
			for _, id := range media.ActiveTracks {
				if track.ID == id {
					return track, true
				}
			}
		}
	}
	return track{}, false
}

func reloadOptions(media mediaStatus) options {
	opt := options{address: media.Media.URL, title: media.Media.Metadata.Title}
	if position := media.position(); position != nil {
		opt.seconds = *position
	}
	if images := media.Media.Metadata.Images; len(images) != 0 {
		opt.thumb = images[0].URL
	}
	return opt
}

func (r *receiver) setSubtitles(ctx context.Context, app application, media mediaStatus, opt options, send func(context.Context, row) error) error {
	if media.Media == nil || !webAddress(media.Media.URL) {
		return commandError{"not_found", "Nothing is playing on the TV."}
	}
	if opt.subtitles == "" {
		if len(media.ActiveTracks) == 0 {
			return nil
		}
		return send(ctx, row{"type": "EDIT_TRACKS_INFO", "activeTrackIds": []int{}})
	}
	if current, ok := activeTrack(media); ok && mediaPath(current.URL) == mediaPath(opt.subtitles) {
		return nil
	}
	for _, track := range media.Media.Tracks {
		if track.URL == opt.subtitles {
			return send(ctx, row{"type": "EDIT_TRACKS_INFO", "activeTrackIds": []int{track.ID}})
		}
	}
	reload := reloadOptions(media)
	reload.subtitles, reload.language = opt.subtitles, opt.language
	return r.wire.send(ctx, app.Transport, mediaNS, loadCommand(reload, media.State != "PAUSED"))
}
