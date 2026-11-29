package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

type row = map[string]any

type options struct {
	command, id, host, name, title, thumb, address, subtitles, language string
	level, muted                                                        string
	seconds, timeout, answerWait, interval, lifetime                    float64
}

type commandError struct{ code, message string }

func (e commandError) Error() string { return e.message }

func badRequest(message string) error { return commandError{"bad_request", message} }

func parseOptions(argv []string) (options, error) {
	var opt options
	if len(argv) == 0 {
		return opt, badRequest("A Cast command is required.")
	}
	opt.command = argv[0]
	switch opt.command {
	case "discover", "play", "stop", "pause", "resume", "seek", "subtitles", "volume", "status", "watch":
	default:
		return opt, badRequest("Unknown Cast command.")
	}
	flags := flag.NewFlagSet("cast", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&opt.id, "id", "", "")
	flags.StringVar(&opt.host, "host", "", "")
	flags.StringVar(&opt.name, "name", "", "")
	flags.String("model", "", "")
	flags.Int("port", 8009, "")
	flags.StringVar(&opt.title, "title", "", "")
	flags.StringVar(&opt.thumb, "thumb", "", "")
	flags.StringVar(&opt.address, "url", "", "")
	flags.StringVar(&opt.subtitles, "subtitles", "", "")
	flags.StringVar(&opt.language, "subtitles-lang", "und", "")
	flags.StringVar(&opt.level, "level", "", "")
	flags.StringVar(&opt.muted, "muted", "", "")
	flags.Float64Var(&opt.seconds, "seconds", -1, "")
	flags.Float64Var(&opt.timeout, "timeout", 20, "")
	flags.Float64Var(&opt.answerWait, "answer-wait", 0, "")
	flags.Float64Var(&opt.interval, "interval", 4, "")
	flags.Float64Var(&opt.lifetime, "lifetime", 0, "")
	if err := flags.Parse(argv[1:]); err != nil || flags.NArg() != 0 {
		return opt, badRequest("Invalid Cast command arguments.")
	}
	for _, n := range []float64{opt.seconds, opt.timeout, opt.answerWait, opt.interval, opt.lifetime} {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return opt, badRequest("Cast command values must be finite.")
		}
	}
	opt.id = strings.TrimSpace(opt.id)
	if opt.command != "discover" && opt.id == "" {
		return opt, badRequest("A Cast device is required.")
	}
	if opt.command == "play" && !webAddress(opt.address) {
		return opt, badRequest("A video web address is required.")
	}
	if opt.subtitles != "" && !webAddress(opt.subtitles) {
		return opt, badRequest("A subtitle address must be a web address.")
	}
	if opt.command == "seek" && opt.seconds < 0 {
		return opt, badRequest("A seek time is required.")
	}
	return opt, nil
}

func webAddress(address string) bool {
	u, err := url.Parse(address)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

func seconds(n, lower, upper float64) time.Duration {
	return time.Duration(math.Max(lower, math.Min(upper, n)) * float64(time.Second))
}

type receiverSlot struct {
	gate      chan struct{}
	mu        sync.Mutex
	receiver  *receiver
	forgotten bool
}

type agent struct {
	mu    sync.Mutex
	slots map[string]*receiverSlot
}

func newAgent() *agent {
	return &agent{slots: make(map[string]*receiverSlot)}
}

func findAndConnect(ctx context.Context, opt options) (*receiver, error) {
	id := canonicalID(opt.id)
	// Recheck the UUID on a new connection. A remembered IP can now belong
	// to a different TV, and a live connection can be reused without discovery.
	hosts := knownHosts()
	if opt.host != "" {
		hosts = append(hosts, opt.host)
	}
	scan, cancel := context.WithTimeout(ctx, 7*time.Second)
	found, err := discoverDevices(scan, hosts, id)
	cancel()
	for _, d := range found {
		if d.ID == id || (id == "" && (d.Name == opt.id || (opt.host != "" && d.Host == opt.host))) {
			return openReceiver(ctx, d)
		}
	}
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, commandError{"not_found", "That Cast device is not on the network."}
}

func (a *agent) connection(ctx context.Context, opt options) (*receiver, error) {
	id := canonicalID(opt.id)
	if id == "" {
		id = opt.id
	}
	a.mu.Lock()
	slot := a.slots[id]
	if slot == nil {
		slot = &receiverSlot{gate: make(chan struct{}, 1)}
		a.slots[id] = slot
	}
	a.mu.Unlock()
	select {
	case slot.gate <- struct{}{}:
		defer func() { <-slot.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	slot.mu.Lock()
	old, forgotten := slot.receiver, slot.forgotten
	slot.mu.Unlock()
	if forgotten {
		return nil, context.Canceled
	}
	if old != nil {
		select {
		case <-old.wire.done:
		default:
			return old, nil
		}
	}
	r, err := findAndConnect(ctx, opt)
	if err != nil {
		return nil, err
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.forgotten {
		r.wire.close()
		return nil, context.Canceled
	}
	slot.receiver = r
	return r, nil
}

func (a *agent) forget(id string) {
	if canonical := canonicalID(id); canonical != "" {
		id = canonical
	}
	a.mu.Lock()
	slot := a.slots[id]
	delete(a.slots, id)
	a.mu.Unlock()
	if slot != nil {
		slot.mu.Lock()
		slot.forgotten = true
		if slot.receiver != nil {
			slot.receiver.wire.close()
		}
		slot.mu.Unlock()
	}
}

func (a *agent) run(ctx context.Context, argv []string, emit func(row)) error {
	opt, err := parseOptions(argv)
	if err != nil {
		return err
	}
	limit := seconds(opt.timeout, 1, 50)
	if opt.command == "discover" {
		scan, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		items, err := discoverDevices(scan, knownHosts(), "")
		if err != nil {
			return err
		}
		emit(row{"ok": true, "items": items})
		return nil
	}
	if opt.command == "seek" && opt.answerWait > 0 {
		limit += seconds(opt.answerWait, 1, 120)
	}
	connect, cancel := context.WithTimeout(ctx, min(limit, 18*time.Second))
	r, err := a.connection(connect, opt)
	cancel()
	if err != nil {
		return err
	}
	if opt.command == "watch" {
		return r.watch(ctx, opt, emit)
	}
	action, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	result, err := r.command(action, opt)
	if err == nil {
		emit(result)
	}
	return err
}

func reportError(err error, emit func(row)) {
	var known commandError
	switch {
	case errors.As(err, &known):
		emit(row{"ok": false, "code": known.code, "error": known.message})
	case errors.Is(err, context.DeadlineExceeded):
		emit(row{"ok": false, "code": "timeout", "error": "The Cast device did not answer in time."})
	default:
		emit(row{"ok": false, "code": "unavailable", "error": "The Cast device is not answering."})
	}
}

type incoming struct {
	Rid    *uint64
	Argv   []string
	Ping   *uint64
	Cancel *uint64
	Forget string
}

func serve(in io.Reader, out io.Writer, run func(context.Context, []string, func(row)) error, forget func(string)) {
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 4096), 1<<20)
	var output, requests sync.Mutex
	pending := make(map[uint64]context.CancelFunc)
	encoder := json.NewEncoder(out)
	write := func(value row) {
		output.Lock()
		defer output.Unlock()
		_ = encoder.Encode(value)
	}
	for scan.Scan() {
		var req incoming
		if json.Unmarshal(scan.Bytes(), &req) != nil {
			continue
		}
		switch {
		case req.Ping != nil:
			write(row{"pong": *req.Ping})
		case req.Cancel != nil:
			requests.Lock()
			cancel := pending[*req.Cancel]
			requests.Unlock()
			if cancel != nil {
				cancel()
			}
		case req.Forget != "":
			forget(req.Forget)
		case req.Rid != nil && req.Argv != nil:
			rid := *req.Rid
			requests.Lock()
			if pending[rid] != nil {
				requests.Unlock()
				continue
			}
			ctx, cancel := context.WithCancel(context.Background())
			pending[rid] = cancel
			requests.Unlock()
			go func() {
				defer cancel()
				emit := func(value row) {
					// A status snapshot can also be consumed by another watcher.
					tagged := row{"rid": rid}
					for key, entry := range value {
						tagged[key] = entry
					}
					write(tagged)
				}
				code := 0
				if err := run(ctx, req.Argv, emit); err != nil && !errors.Is(err, context.Canceled) {
					reportError(err, emit)
					code = 1
				}
				requests.Lock()
				delete(pending, rid)
				requests.Unlock()
				emit(row{"end": true, "code": code})
			}()
		}
	}
	requests.Lock()
	for _, cancel := range pending {
		cancel()
	}
	requests.Unlock()
}

func main() {
	a := newAgent()
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		serve(os.Stdin, os.Stdout, a.run, a.forget)
		return
	}
	encoder := json.NewEncoder(os.Stdout)
	emit := func(value row) { _ = encoder.Encode(value) }
	if err := a.run(context.Background(), os.Args[1:], emit); err != nil {
		reportError(err, emit)
		os.Exit(1)
	}
}

func stringField(value any) string {
	text, _ := value.(string)
	return text
}

func replyError(reply row) error {
	switch stringField(reply["type"]) {
	case "INVALID_REQUEST", "LOAD_FAILED", "LOAD_CANCELLED", "LAUNCH_ERROR", "INVALID_PLAYER_STATE":
		return fmt.Errorf("receiver returned %s", reply["type"])
	}
	return nil
}
