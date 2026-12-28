package test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
)

// cutter is between ba-incident and MySQL. It cuts the connection once the server has changed a
// table, before ba-incident knows it.
type cutter struct {
	address string
	cuts    atomic.Int64
}

func newCutter(t *testing.T, server string) *cutter {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	c := &cutter{address: listener.Addr().String()}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go c.serve(client, server)
		}
	}()
	return c
}

func (c *cutter) serve(client net.Conn, address string) {
	defer func() { _ = client.Close() }()
	server, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp", address)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	var changing atomic.Bool
	go func() {
		defer func() { _ = server.Close() }()
		for {
			packet, err := readPacket(client)
			if err != nil {
				return
			}
			query, isQuery := bytes.CutPrefix(packet[4:], []byte{3})
			text := string(query)
			changing.Store(isQuery && (strings.HasPrefix(text, "CREATE") || strings.HasPrefix(text, "ALTER")) && !strings.Contains(text, "IF NOT EXISTS"))
			if _, err := server.Write(packet); err != nil {
				return
			}
		}
	}()
	for {
		packet, err := readPacket(server)
		if err != nil {
			return
		}
		if changing.Load() && len(packet) > 4 && packet[4] == 0 { // It is done.
			c.cuts.Add(1)
			return
		}
		if _, err := client.Write(packet); err != nil {
			return
		}
	}
}

// readPacket reads a packet of MySQL: its size in three bytes, its number, then its content.
func readPacket(r io.Reader) ([]byte, error) {
	header := make([]byte, 4)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, err
	}
	packet := append(header, make([]byte, int(header[0])|int(header[1])<<8|int(header[2])<<16)...)
	_, err := io.ReadFull(r, packet[4:])
	return packet, err
}

// testIncidentInterrupted stops the first start after each change of the tables. The database must be empty.
func testIncidentInterrupted(t *testing.T, address string) {
	const settings = "servers: [{name: a, url: \"http://127.0.0.1:1\"}]\ndatabase: {type: mysql, address: %q, name: bealerted, username: bealerted, password: bealerted}\n"
	start := func(t *testing.T, address string) (code int, logs string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		path := filepath.Join(t.TempDir(), "ba-incident.yml")
		if err := os.WriteFile(path, []byte("web: {listen: \"localhost:0\"}\n"+fmt.Sprintf(settings, address)), 0o600); err != nil {
			t.Fatal(err)
		}
		out := &safeBuffer{}
		done := make(chan int, 1)
		go func() { done <- incident.Run(ctx, []string{"run", "--config", path}, "1.2.3", io.Discard, out) }()
		for {
			select {
			case code := <-done:
				return code, out.String()
			case <-time.After(10 * time.Millisecond):
				if strings.Contains(out.String(), "msg=started") {
					cancel()
				}
			}
		}
	}

	// The tables of another program are left alone, even with the same columns.
	for _, table := range []string{
		"CREATE TABLE incidents (id BIGINT, title TEXT)",
		"CREATE TABLE incidents (id BIGINT, title TEXT, search_text TEXT, level TEXT, status TEXT, created_at BIGINT, created_by TEXT, updated_at BIGINT, resolved_at BIGINT)",
	} {
		useDatabase(t, "mysql", address, table)
		useDatabase(t, "mysql", address, "INSERT INTO incidents (id, title) VALUES (1, 'theirs')")
		for range 2 {
			if code, logs := start(t, address); code != 1 || !strings.Contains(logs, "the table incidents already exists") {
				t.Fatalf("another table: code %d: %s", code, logs)
			}
		}
		useDatabase(t, "mysql", address, "DROP TABLE incidents")
	}

	c := newCutter(t, address)
	for n := int64(1); ; n++ {
		code, logs := start(t, c.address)
		if code == 0 {
			break
		}
		if c.cuts.Load() != n {
			t.Fatalf("start %d, after %d cuts: code %d: %s", n, c.cuts.Load(), code, logs)
		}
	}
	if n := c.cuts.Load(); n < 20 {
		t.Errorf("%d cuts, want one for each change of the tables", n)
	}
}
