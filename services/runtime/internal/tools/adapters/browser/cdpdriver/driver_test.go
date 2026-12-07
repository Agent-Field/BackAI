// SPDX-License-Identifier: Apache-2.0

package cdpdriver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- Validation contract ---
//
// 1. Endpoints whose host is loopback / RFC-1918 / link-local / CGNAT /
//    metadata are refused unless AllowPrivate is set.
// 2. Verbs after Close() fail with ErrClosed.
// 3. An Endpoint error is surfaced to the caller verbatim (wrapped).
// 4. When the endpoint is dialed but unreachable, the verb fails AND the
//    provider cleanup fires exactly once (no leaked provider sessions);
//    a subsequent verb retries Endpoint (the session was dropped).
// 5. A hosted-provider endpoint (auth token in the query string) is dialed
//    exactly as given: the browser service sees the original path and
//    query on its first request, and no /json/version discovery request
//    is sent to it.
// 6. A failed dial never leaks the endpoint's query (the token) into the
//    error returned to the caller.

func TestCheckEndpointBlocksPrivateRanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	blocked := []string{
		"ws://127.0.0.1:9222",
		"ws://10.1.2.3:3000",
		"ws://172.16.0.9:3000",
		"ws://192.168.1.10:3000",
		"ws://169.254.169.254/latest",
		"ws://100.64.0.1:3000",
		"ws://[::1]:9222",
		"ws://[fe80::1]:9222",
		"ws://[::ffff:127.0.0.1]:9222", // IPv4-mapped IPv6
		"wss://metadata.google.internal/x",
	}
	for _, u := range blocked {
		if err := CheckEndpoint(ctx, u); err == nil {
			t.Errorf("CheckEndpoint(%q) = nil, want blocked", u)
		}
	}

	// Public literal IPs pass without DNS.
	allowed := []string{"wss://93.184.216.34:443/cdp", "ws://8.8.8.8:9222"}
	for _, u := range allowed {
		if err := CheckEndpoint(ctx, u); err != nil {
			t.Errorf("CheckEndpoint(%q) = %v, want nil", u, err)
		}
	}

	// Non-websocket schemes are refused outright.
	if err := CheckEndpoint(ctx, "http://93.184.216.34/json"); err == nil {
		t.Error("CheckEndpoint(http://...) = nil, want scheme error")
	}
}

func TestVerbsAfterCloseReturnErrClosed(t *testing.T) {
	t.Parallel()
	d := New(Options{
		AllowPrivate: true,
		Endpoint: func(context.Context, string) (string, func(), error) {
			return "ws://127.0.0.1:1", nil, nil
		},
	})
	d.Close()
	if _, err := d.Navigate(context.Background(), "s", "https://example.com"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Navigate after Close = %v, want ErrClosed", err)
	}
	d.Close() // idempotent
}

func TestEndpointErrorSurfacesToCaller(t *testing.T) {
	t.Parallel()
	boom := errors.New("no capacity")
	d := New(Options{
		AllowPrivate: true,
		Endpoint: func(context.Context, string) (string, func(), error) {
			return "", nil, boom
		},
	})
	defer d.Close()
	if _, err := d.ExtractText(context.Background(), "s"); !errors.Is(err, boom) {
		t.Fatalf("ExtractText = %v, want wrapped %v", err, boom)
	}
}

func TestDialFailureFiresCleanupOnceAndRetriesEndpoint(t *testing.T) {
	t.Parallel()

	// A TCP listener that accepts and immediately closes: the websocket
	// dial reliably fails without a real browser.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	var endpointCalls, cleanups atomic.Int32
	d := New(Options{
		AllowPrivate:    true,
		NavigateTimeout: 5 * time.Second,
		Endpoint: func(context.Context, string) (string, func(), error) {
			endpointCalls.Add(1)
			return fmt.Sprintf("ws://%s", ln.Addr()), func() { cleanups.Add(1) }, nil
		},
	})

	for i := 1; i <= 2; i++ {
		_, err := d.Navigate(context.Background(), "sess-a", "https://example.com")
		if err == nil {
			t.Fatalf("Navigate #%d succeeded against a dead endpoint", i)
		}
		if strings.Contains(err.Error(), "not configured") {
			t.Fatalf("Navigate #%d returned unexpected error class: %v", i, err)
		}
	}
	d.Close() // waits for async cleanups

	if got := endpointCalls.Load(); got != 2 {
		t.Errorf("Endpoint called %d times, want 2 (session dropped after dial failure)", got)
	}
	if got := cleanups.Load(); got != 2 {
		t.Errorf("cleanup fired %d times, want 2 (once per failed connect)", got)
	}
}

// TestHostedEndpointDialedAsGivenAndTokenNotLeaked covers contract items 5
// and 6: a provider URL with a token in the query is dialed untouched, and
// a failed dial does not echo the token back in the error.
func TestHostedEndpointDialedAsGivenAndTokenNotLeaked(t *testing.T) {
	t.Parallel()

	// A TCP listener that records the request line of every connection
	// and then closes it, so the websocket handshake fails without a
	// real browser.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var (
		mu       sync.Mutex
		requests []string
		served   = make(chan struct{})
	)
	go func() {
		defer close(served)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			line, _ := bufio.NewReader(c).ReadString('\n')
			mu.Lock()
			requests = append(requests, strings.TrimSpace(line))
			mu.Unlock()
			c.Close()
		}
	}()

	const secret = "s3cr3t-token"
	d := New(Options{
		AllowPrivate:    true,
		NavigateTimeout: 5 * time.Second,
		Endpoint: func(context.Context, string) (string, func(), error) {
			return fmt.Sprintf("ws://%s/?token=%s&sessionId=abc", ln.Addr(), secret), nil, nil
		},
	})
	_, err = d.Navigate(context.Background(), "sess-hosted", "https://example.com")
	d.Close()
	if err == nil {
		t.Fatal("Navigate succeeded against a listener that is not a browser")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("dial error leaks the endpoint token: %v", err)
	}

	ln.Close()
	<-served
	mu.Lock()
	got := append([]string(nil), requests...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("browser service saw %d requests %q, want exactly 1 (no discovery probe)", len(got), got)
	}
	if want := "GET /?token=" + secret + "&sessionId=abc HTTP/1.1"; got[0] != want {
		t.Errorf("first request = %q, want %q", got[0], want)
	}
}
