package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ipcClient is a thin, concurrency-safe JSON-lines client for mpv's IPC
// socket. Replies are intentionally ignored; property-change events are
// handled by the reader that owns the connection.
type ipcClient struct {
	conn   net.Conn
	mu     sync.Mutex
	closed atomic.Bool
}

func newIPCClient(conn net.Conn) *ipcClient {
	return &ipcClient{conn: conn}
}

func (c *ipcClient) send(command interface{}) error {
	if c == nil || c.conn == nil {
		return fmt.Errorf("mpv IPC is not connected")
	}
	data, err := json.Marshal(map[string]interface{}{"command": command})
	if err != nil {
		return err
	}
	data = append(data, '\n')

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return fmt.Errorf("mpv IPC is closed")
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	if _, err := c.conn.Write(data); err != nil {
		return err
	}
	return c.conn.SetWriteDeadline(time.Time{})
}

func (c *ipcClient) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Swap(true) {
		return
	}
	_ = c.conn.Close()
}

func ipcSocketPath(attempt int) string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("longwave-%d-%d.sock", os.Getpid(), attempt))
}

type mpvEvent struct {
	Event string          `json:"event"`
	Name  string          `json:"name"`
	Data  json.RawMessage `json:"data"`
}

// parseMPVLine extracts a track title from an mpv property-change event.
// It returns ok=false for replies and unrelated events.
func parseMPVLine(line string) (track string, ok bool) {
	var ev mpvEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return "", false
	}
	if ev.Event != "property-change" {
		return "", false
	}

	var value string
	switch ev.Name {
	case "metadata":
		value = metadataTitle(ev.Data)
	case "media-title":
		_ = json.Unmarshal(ev.Data, &value)
	}
	value = sanitizeText(value)
	if value == "" {
		return "", false
	}
	return shorten(value, 160), true
}

// watchIPC waits for mpv to create its socket, subscribes to metadata, and
// publishes track titles until the session stops or the connection closes.
func (p *Player) watchIPC(pb *playback, path string) {
	deadline := time.Now().Add(3 * time.Second)
	var conn net.Conn
	for time.Now().Before(deadline) {
		select {
		case <-pb.stopCh:
			return
		default:
		}
		c, err := net.DialTimeout("unix", path, 200*time.Millisecond)
		if err == nil {
			conn = c
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if conn == nil {
		return
	}

	client := newIPCClient(conn)
	p.mu.Lock()
	if p.active != pb || pb.stopped.Load() {
		p.mu.Unlock()
		client.close()
		_ = os.Remove(path)
		return
	}
	pb.ipc = client
	volume, paused := p.volume, p.paused
	p.mu.Unlock()

	defer func() {
		client.close()
		_ = os.Remove(path)
		p.mu.Lock()
		if pb.ipc == client {
			pb.ipc = nil
		}
		p.mu.Unlock()
	}()

	_ = client.send([]interface{}{"set_property", "volume", volume * 100})
	_ = client.send([]interface{}{"set_property", "pause", paused})
	_ = client.send([]interface{}{"observe_property", 1, "metadata"})
	_ = client.send([]interface{}{"observe_property", 2, "media-title"})

	scanner := bufio.NewScanner(conn)
	last := ""
	for scanner.Scan() {
		select {
		case <-pb.stopCh:
			return
		default:
		}
		track, ok := parseMPVLine(scanner.Text())
		if !ok || track == last {
			continue
		}
		last = track
		p.emitMetadata(pb, track)
	}
}

func metadataTitle(data json.RawMessage) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return ""
	}
	for _, key := range []string{"title", "icy-title", "artist", "album"} {
		raw, exists := fields[key]
		if !exists {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			continue
		}
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
