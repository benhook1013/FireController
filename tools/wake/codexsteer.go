package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// errNotSteered means the chat is not running a turn on the shared Codex
// app-server, so the wake falls back to the queue.
var errNotSteered = errors.New("not steered")

// codexControlSocket is the managed Codex app-server ("codex app-server
// daemon"). Chats opened in the Codex app through its remote-control
// registration live there, and only a client of that process can steer them.
func codexControlSocket() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		dir, _ := os.UserHomeDir()
		home = filepath.Join(dir, ".codex")
	}
	return filepath.Join(home, "app-server-control", "app-server-control.sock")
}

// steerCodex adds the text to the thread's running turn (turn/steer) when the
// thread is loaded on the shared app-server and a turn is in progress. Any
// other state returns errNotSteered.
func steerCodex(ctx context.Context, socket, thread, text string) error {
	if _, err := os.Stat(socket); err != nil {
		return fmt.Errorf("%w: no shared Codex app-server", errNotSteered)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rpc, err := dialAppServer(ctx, socket)
	if err != nil {
		return err
	}
	defer rpc.Close()

	var loaded struct {
		Data []string `json:"data"`
	}
	if err := rpc.call("thread/loaded/list", map[string]any{}, &loaded); err != nil {
		return err
	}
	if !slices.Contains(loaded.Data, thread) {
		return fmt.Errorf("%w: chat is not open on the shared Codex app-server", errNotSteered)
	}
	var turns struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := rpc.call("thread/turns/list", map[string]any{"threadId": thread, "limit": 1, "sortDirection": "desc", "itemsView": "notLoaded"}, &turns); err != nil {
		return err
	}
	if len(turns.Data) == 0 || turns.Data[0].Status != "inProgress" {
		return fmt.Errorf("%w: chat is idle", errNotSteered)
	}
	params := map[string]any{
		"threadId":       thread,
		"expectedTurnId": turns.Data[0].ID,
		"input":          []map[string]any{{"type": "text", "text": text}},
	}
	if err := rpc.call("turn/steer", params, nil); err != nil {
		// A turn that ended in between, or a turn kind Codex will not steer
		// (such as a goal turn), still takes the wake through the queue.
		return fmt.Errorf("%w: turn/steer: %v", errNotSteered, err)
	}
	return nil
}

// loadCodexThread makes sure the shared app-server has the thread loaded, so
// it runs the thread's queue by itself. The app-server unloads a chat once the
// Codex app lets go of it, and nothing runs an unloaded chat's queue until a
// client resumes it, so a queued wake would otherwise wait until the chat is
// next opened. It returns true when it loaded the thread. The helper
// unsubscribes at once: it only needs the thread loaded, not its events.
func loadCodexThread(ctx context.Context, socket, thread string) (bool, error) {
	if _, err := os.Stat(socket); err != nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rpc, err := dialAppServer(ctx, socket)
	if err != nil {
		return false, err
	}
	defer rpc.Close()
	var loaded struct {
		Data []string `json:"data"`
	}
	if err := rpc.call("thread/loaded/list", map[string]any{}, &loaded); err != nil {
		return false, err
	}
	if slices.Contains(loaded.Data, thread) {
		return false, nil
	}
	if err := rpc.call("thread/resume", map[string]any{"threadId": thread, "excludeTurns": true}, nil); err != nil {
		return false, err
	}
	if err := rpc.call("thread/unsubscribe", map[string]any{"threadId": thread}, nil); err != nil {
		return true, err
	}
	return true, nil
}

// appServerRPC speaks JSON-RPC to the app-server control socket, which serves
// a WebSocket (text frames) over the Unix socket.
type appServerRPC struct {
	conn   net.Conn
	reader *bufio.Reader
	next   int
}

func dialAppServer(ctx context.Context, socket string) (*appServerRPC, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, fmt.Errorf("%w: shared Codex app-server: %v", errNotSteered, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	request := "GET / HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(key) + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, request); err != nil {
		conn.Close()
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("app-server upgrade: %s", response.Status)
	}
	rpc := &appServerRPC{conn: conn, reader: reader}
	if err := rpc.call("initialize", map[string]any{"clientInfo": map[string]any{"name": "fc-wake", "version": "1"}}, nil); err != nil {
		conn.Close()
		return nil, err
	}
	if err := rpc.write(map[string]any{"method": "initialized"}); err != nil {
		conn.Close()
		return nil, err
	}
	return rpc, nil
}

func (r *appServerRPC) Close() error { return r.conn.Close() }

// call sends one request and reads until its reply, skipping notifications.
func (r *appServerRPC) call(method string, params any, result any) error {
	r.next++
	id := r.next
	if err := r.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		data, err := r.read()
		if err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		var reply struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &reply) != nil || reply.ID == nil || *reply.ID != id || reply.Method != "" {
			continue
		}
		if reply.Error != nil {
			return fmt.Errorf("%s: %s", method, reply.Error.Message)
		}
		if result != nil {
			return json.Unmarshal(reply.Result, result)
		}
		return nil
	}
}

// write sends one masked text frame, as a WebSocket client must.
func (r *appServerRPC) write(message any) error {
	payload, err := json.Marshal(message)
	if err != nil {
		return err
	}
	header := []byte{0x81}
	switch n := len(payload); {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n < 1<<16:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = append(header, 0x80|127)
		header = binary.BigEndian.AppendUint64(header, uint64(n))
	}
	mask := make([]byte, 4)
	_, _ = rand.Read(mask)
	frame := append(header, mask...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}
	_, err = r.conn.Write(frame)
	return err
}

// read returns the next complete text message, answering pings and joining
// continuation frames.
func (r *appServerRPC) read() ([]byte, error) {
	var message []byte
	for {
		head := make([]byte, 2)
		if _, err := io.ReadFull(r.reader, head); err != nil {
			return nil, err
		}
		final, opcode := head[0]&0x80 != 0, head[0]&0x0f
		length := uint64(head[1] & 0x7f)
		switch length {
		case 126:
			ext := make([]byte, 2)
			if _, err := io.ReadFull(r.reader, ext); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext))
		case 127:
			ext := make([]byte, 8)
			if _, err := io.ReadFull(r.reader, ext); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext)
		}
		if length > 64<<20 {
			return nil, fmt.Errorf("app-server frame too large (%d bytes)", length)
		}
		var mask []byte
		if head[1]&0x80 != 0 {
			mask = make([]byte, 4)
			if _, err := io.ReadFull(r.reader, mask); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(r.reader, payload); err != nil {
			return nil, err
		}
		for i := range payload {
			if mask != nil {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x8:
			return nil, io.EOF
		case 0x9:
			if err := r.control(0xA, payload); err != nil {
				return nil, err
			}
			continue
		case 0xA:
			continue
		}
		message = append(message, payload...)
		if final {
			return message, nil
		}
	}
}

func (r *appServerRPC) control(opcode byte, payload []byte) error {
	mask := make([]byte, 4)
	_, _ = rand.Read(mask)
	frame := []byte{0x80 | opcode, 0x80 | byte(len(payload))}
	frame = append(frame, mask...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}
	_, err := r.conn.Write(frame)
	return err
}
