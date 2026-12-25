package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func tsPackets(n int, mark byte) []byte {
	b := bytes.Repeat([]byte{mark}, n*tsPacketSize)
	for i := 0; i < len(b); i += tsPacketSize {
		copy(b[i:], []byte{0x47, 0x01, 0x00, 0x10})
	}
	return b
}

func TestAlignTS(t *testing.T) {
	p := tsPackets(40, 0xAA)
	got, _ := io.ReadAll(alignTS(bytes.NewReader(append([]byte{1, 2, 3}, p...))))
	if !bytes.Equal(got, p) {
		t.Fatal("leading garbage was not dropped")
	}
	got, _ = io.ReadAll(alignTS(bytes.NewReader([]byte("short"))))
	if string(got) != "short" {
		t.Fatal("non-TS input was changed")
	}
}

// The client must survive a source that dies mid-packet and go on with the next
// one, still aligned to packet boundaries.
func TestClientSurvivesSourceSwitch(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) == 1 {
			w.Write(append(tsPackets(300, 0xAA), 0x47, 1, 2)) // ends inside a packet
			return
		}
		for r.Context().Err() == nil {
			w.Write(tsPackets(300, 0xBB))
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}))
	defer srv.Close()
	ch := make(chan []byte, BufferQueueSize)
	s := &Stream{Key: "main:1", Urls: []string{srv.URL + "/a.ts"}, Clients: map[chan []byte]context.Context{ch: context.Background()}}
	go startProducer(s)
	defer func() {
		s.Mu.Lock()
		s.Active = false
		if s.CancelFunc != nil {
			s.CancelFunc()
		}
		s.Mu.Unlock()
	}()
	var first, second bool
	deadline := time.After(10 * time.Second)
	for !second {
		select {
		case c, ok := <-ch:
			if !ok {
				t.Fatal("client was disconnected on the source switch")
			}
			if len(c)%tsPacketSize != 0 || c[0] != 0x47 {
				t.Fatalf("misaligned chunk of %d bytes", len(c))
			}
			first = first || c[10] == 0xAA
			second = c[10] == 0xBB
		case <-deadline:
			t.Fatal("no data from the second source")
		}
	}
	if !first {
		t.Fatal("first source delivered nothing")
	}
}
