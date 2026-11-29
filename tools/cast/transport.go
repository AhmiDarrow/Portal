package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gogo/protobuf/proto"
	pb "github.com/vishen/go-chromecast/cast/proto"
)

const (
	rootReceiver  = "receiver-0"
	castSender    = "sender-0"
	receiverNS    = "urn:x-cast:com.google.cast.receiver"
	mediaNS       = "urn:x-cast:com.google.cast.media"
	connectionNS  = "urn:x-cast:com.google.cast.tp.connection"
	heartbeatNS   = "urn:x-cast:com.google.cast.tp.heartbeat"
	maxCastFrame  = 1 << 20
	castWriteTime = 5 * time.Second
	heartbeatTick = 5 * time.Second
	heartbeatWait = 15 * time.Second
)

type castRequest struct {
	destination string
	namespace   string
	reply       chan row
}

type transport struct {
	conn      net.Conn
	onMessage func(source, namespace string, body []byte)
	done      chan struct{}
	closeOnce sync.Once
	writer    chan struct{}

	mu      sync.Mutex
	next    int32
	pending map[int32]castRequest
}

func dialCast(ctx context.Context, d device, onMessage func(source, namespace string, body []byte)) (*transport, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	// Cast receivers use device certificates outside the system CA store. The
	// address comes from Portal's local discovery and device matching.
	dialer := tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}}
	addr := net.JoinHostPort(strings.Trim(d.Host, "[]"), strconv.Itoa(d.Port))
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	t := newCastTransport(conn, onMessage)
	if err := t.send(ctx, rootReceiver, connectionNS, row{"type": "CONNECT"}); err != nil {
		t.close()
		return nil, err
	}
	return t, nil
}

func newCastTransport(conn net.Conn, onMessage func(string, string, []byte)) *transport {
	// Some receivers broadcast command replies to every sender. A separate
	// starting sequence makes it unlikely another sender used our request ID.
	var seed [4]byte
	_, _ = rand.Read(seed[:])
	t := &transport{
		conn: conn, onMessage: onMessage, done: make(chan struct{}),
		writer: make(chan struct{}, 1), pending: make(map[int32]castRequest),
		next: int32(binary.BigEndian.Uint32(seed[:]) & 0x3fffffff),
	}
	go t.read()
	go t.heartbeat()
	return t
}

func (t *transport) close() {
	t.closeOnce.Do(func() {
		close(t.done)
		_ = t.conn.SetDeadline(time.Now())
		_ = t.conn.Close()
	})
}

func (t *transport) send(ctx context.Context, destination, namespace string, data row) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	message, err := castFrame(castSender, destination, namespace, string(body))
	if err != nil {
		return err
	}
	select {
	case <-t.done:
		return net.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	case t.writer <- struct{}{}:
		defer func() { <-t.writer }()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(castWriteTime)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	if err := t.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = t.conn.SetWriteDeadline(time.Now())
		close(interrupted)
	})
	count, err := t.conn.Write(message)
	if !stop() {
		<-interrupted
	}
	if err == nil && count != len(message) {
		err = io.ErrShortWrite
	}
	if err != nil {
		// A partial frame cannot be resumed or followed by another message.
		t.close()
	}
	return err
}

// beginRequest registers a reply route and writes the request before returning.
// The caller can wait on the reply alongside receiver status events.
func (t *transport) beginRequest(ctx context.Context, destination, namespace string, data row) (<-chan row, func(), error) {
	reply := make(chan row, 1)
	t.mu.Lock()
	for {
		t.next++
		if t.next <= 0 {
			t.next = 1
		}
		if _, occupied := t.pending[t.next]; !occupied {
			break
		}
	}
	id := t.next
	t.pending[id] = castRequest{destination, namespace, reply}
	t.mu.Unlock()
	unregister := func() {
		t.mu.Lock()
		if current, ok := t.pending[id]; ok && current.reply == reply {
			delete(t.pending, id)
		}
		t.mu.Unlock()
	}

	payload := make(row, len(data)+1)
	for name, value := range data {
		payload[name] = value
	}
	payload["requestId"] = id
	if err := t.send(ctx, destination, namespace, payload); err != nil {
		unregister()
		// A caller can treat a response deadline as "sent but unanswered".
		// A canceled or failed write should never be reported that way.
		return nil, nil, fmt.Errorf("Cast request could not be sent: %v", err)
	}
	return reply, unregister, nil
}

func (t *transport) request(ctx context.Context, destination, namespace string, data row) (row, error) {
	reply, unregister, err := t.beginRequest(ctx, destination, namespace, data)
	if err != nil {
		return nil, err
	}
	defer unregister()
	select {
	case response := <-reply:
		return response, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.done:
		return nil, net.ErrClosed
	}
}

func (t *transport) read() {
	defer t.close()
	_ = t.conn.SetReadDeadline(time.Now().Add(heartbeatWait))
	for {
		message, err := readCastFrame(t.conn)
		if err != nil {
			return
		}
		if message.GetProtocolVersion() != pb.CastMessage_CASTV2_1_0 ||
			message.GetPayloadType() != pb.CastMessage_STRING ||
			(message.GetDestinationId() != castSender && message.GetDestinationId() != "*") {
			continue
		}
		body := []byte(message.GetPayloadUtf8())
		var payload row
		if json.Unmarshal(body, &payload) != nil {
			continue
		}
		source, namespace := message.GetSourceId(), message.GetNamespace()
		if namespace == heartbeatNS {
			if !t.receiveHeartbeat(source, payload["type"]) {
				return
			}
			continue
		}
		if namespace == connectionNS && source == rootReceiver && payload["type"] == "CLOSE" {
			return
		}
		if t.onMessage != nil {
			t.onMessage(source, namespace, body)
		}
		// A receiver can broadcast a response with the command's request ID.
		// Unsolicited status has ID 0 and updates state without answering it.
		if message.GetDestinationId() == castSender || broadcastReply(namespace, payload["type"]) {
			t.receiveReply(source, namespace, payload)
		}
	}
}

func broadcastReply(namespace string, kind any) bool {
	if namespace == receiverNS {
		return kind == "RECEIVER_STATUS" || kind == "LAUNCH_ERROR" || kind == "INVALID_REQUEST"
	}
	if namespace == mediaNS {
		switch kind {
		case "MEDIA_STATUS", "LOAD_FAILED", "LOAD_CANCELLED", "INVALID_REQUEST", "INVALID_PLAYER_STATE":
			return true
		}
	}
	return false
}

func (t *transport) receiveReply(source, namespace string, payload row) {
	value, ok := payload["requestId"].(float64)
	if !ok || value < 1 || value > 1<<31-1 || float64(int32(value)) != value {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	id := int32(value)
	request, found := t.pending[id]
	if found && source == request.destination && namespace == request.namespace {
		delete(t.pending, id)
		request.reply <- payload
	}
}

func (t *transport) receiveHeartbeat(source string, messageType any) bool {
	if source != rootReceiver {
		return true
	}
	switch messageType {
	case "PING":
		ctx, cancel := context.WithTimeout(context.Background(), castWriteTime)
		defer cancel()
		if err := t.send(ctx, source, heartbeatNS, row{"type": "PONG"}); err != nil {
			return false
		}
	case "PONG":
	default:
		return true
	}
	return t.conn.SetReadDeadline(time.Now().Add(heartbeatWait)) == nil
}

func (t *transport) heartbeat() {
	ticker := time.NewTicker(heartbeatTick)
	defer ticker.Stop()
	for {
		select {
		case <-t.done:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), castWriteTime)
			err := t.send(ctx, rootReceiver, heartbeatNS, row{"type": "PING"})
			cancel()
			if err != nil {
				t.close()
				return
			}
		}
	}
}

func castFrame(source, destination, namespace, body string) ([]byte, error) {
	message, err := proto.Marshal(&pb.CastMessage{
		ProtocolVersion: pb.CastMessage_CASTV2_1_0.Enum(),
		SourceId:        &source, DestinationId: &destination, Namespace: &namespace,
		PayloadType: pb.CastMessage_STRING.Enum(), PayloadUtf8: &body,
	})
	if err != nil {
		return nil, err
	}
	if len(message) > maxCastFrame {
		return nil, fmt.Errorf("Cast message exceeds %d bytes", maxCastFrame)
	}
	frame := make([]byte, 4, 4+len(message))
	binary.BigEndian.PutUint32(frame, uint32(len(message)))
	return append(frame, message...), nil
}

func readCastFrame(r io.Reader) (*pb.CastMessage, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length == 0 || length > maxCastFrame {
		return nil, fmt.Errorf("invalid Cast frame length %d", length)
	}
	message := make([]byte, length)
	if _, err := io.ReadFull(r, message); err != nil {
		return nil, err
	}
	var decoded pb.CastMessage
	if err := proto.Unmarshal(message, &decoded); err != nil {
		return nil, err
	}
	return &decoded, nil
}
