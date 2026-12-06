package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paycrest/paycrest/sender-mcp/paycrest"
	"github.com/paycrest/paycrest/sender-mcp/types"
)

func Test_isTerminalOrderStatus(t *testing.T) {
	for _, s := range []string{"settled", "Settled", "cancelled", "refunded", "expired"} {
		if !isTerminalOrderStatus(s) {
			t.Fatalf("expected terminal: %q", s)
		}
	}
	for _, s := range []string{"pending", "initiated", "fulfilling", "", "x"} {
		if isTerminalOrderStatus(s) {
			t.Fatalf("expected non-terminal: %q", s)
		}
	}
}

func Test_parseV2OrderGETSnapshot(t *testing.T) {
	body := []byte(`{"status":"success","data":{"status":"pending","txHash":"0xabc"}}`)
	snap, ok := parseV2OrderGETSnapshot(body)
	if !ok {
		t.Fatal("expected ok")
	}
	if snap.EnvelopeStatus != "success" || snap.OrderStatus != "pending" || snap.TxHash != "0xabc" {
		t.Fatalf("snap=%+v", snap)
	}
}

func Test_parseV2OrderGETSnapshot_invalidData(t *testing.T) {
	body := []byte(`{"status":"success","data":"not-an-object"}`)
	if _, ok := parseV2OrderGETSnapshot(body); ok {
		t.Fatal("expected parseV2OrderGETSnapshot to reject non-object data")
	}
}

func Test_watchSenderOrderTranscript_pollsToSettled(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"status":"success","data":{"status":"initiated"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"status":"settled","txHash":"0x1234"}}`))
	}))
	t.Cleanup(srv.Close)

	c := paycrest.NewClient(types.Config{
		BaseURL:      srv.URL,
		APIKey:       "test-key",
		HTTPTimeout:  5 * time.Second,
		MaxRespBytes: 1 << 20,
	})
	out, isErr := watchSenderOrderTranscript(t.Context(), c, types.WatchSenderOrderIn{
		ID:              "ord-1",
		PollIntervalSec: 2,
		MaxWaitSec:      10,
	}, "--- test ---", nil)
	if isErr {
		t.Fatalf("expected isErr=false, got:\n%s", out)
	}
	if !strings.Contains(out, "Terminal order status reached") || !strings.Contains(out, "0x1234") {
		t.Fatalf("unexpected transcript:\n%s", out)
	}
}

func Test_watchSenderOrderTranscript_retries429AndPreservesLastBody(t *testing.T) {
	t.Parallel()
	t.Run("recovers_after_429_retry_after_0", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"status":"success","data":{"status":"pending","id":"ord-1"}}`))
				return
			}
			if n == 2 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"status":"error","message":"rate limited"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"success","data":{"status":"settled"}}`))
		}))
		t.Cleanup(srv.Close)

		c := paycrest.NewClient(types.Config{
			BaseURL:      srv.URL,
			APIKey:       "test-key",
			HTTPTimeout:  5 * time.Second,
			MaxRespBytes: 1 << 20,
		})
		out, isErr := watchSenderOrderTranscript(t.Context(), c, types.WatchSenderOrderIn{
			ID:              "ord-1",
			PollIntervalSec: 2,
			MaxWaitSec:      15,
		}, "--- test ---", nil)
		if isErr {
			t.Fatalf("expected isErr=false, got:\n%s", out)
		}
		if !strings.Contains(out, "HTTP 429") || !strings.Contains(out, "Terminal order status reached") {
			t.Fatalf("unexpected transcript:\n%s", out)
		}
	})

	t.Run("cancel_during_429_preserves_last_body", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"status":"success","data":{"status":"pending","id":"ord-1"}}`))
				return
			}
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"status":"error","message":"slow down"}`))
			time.AfterFunc(100*time.Millisecond, cancel)
		}))
		t.Cleanup(srv.Close)

		c := paycrest.NewClient(types.Config{
			BaseURL:      srv.URL,
			APIKey:       "test-key",
			HTTPTimeout:  5 * time.Second,
			MaxRespBytes: 1 << 20,
		})
		start := time.Now()
		out, isErr := watchSenderOrderTranscript(ctx, c, types.WatchSenderOrderIn{
			ID:              "ord-1",
			PollIntervalSec: 2,
			MaxWaitSec:      30,
		}, "--- test ---", nil)
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("expected prompt cancellation, took %v", elapsed)
		}
		if !isErr {
			t.Fatalf("expected isErr=true on cancellation, got:\n%s", out)
		}
		want := "--- Last GET body ---\n{\"status\":\"success\",\"data\":{\"status\":\"pending\",\"id\":\"ord-1\"}}"
		if !strings.Contains(out, want) {
			t.Fatalf("expected preserved last GET body %q in:\n%s", want, out)
		}
	})
}

func Test_watchSenderOrderTranscript_retriesTransient503(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`upstream unavailable`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"status":"settled"}}`))
	}))
	t.Cleanup(srv.Close)

	c := paycrest.NewClient(types.Config{
		BaseURL:      srv.URL,
		APIKey:       "test-key",
		HTTPTimeout:  5 * time.Second,
		MaxRespBytes: 1 << 20,
	})
	out, isErr := watchSenderOrderTranscript(t.Context(), c, types.WatchSenderOrderIn{
		ID:              "ord-1",
		PollIntervalSec: 2,
		MaxWaitSec:      15,
	}, "--- test ---", nil)
	if isErr {
		t.Fatalf("expected isErr=false, got:\n%s", out)
	}
	if !strings.Contains(out, "HTTP 503 (transient 1/5)") || !strings.Contains(out, "Terminal order status reached") {
		t.Fatalf("unexpected transcript:\n%s", out)
	}
}

func Test_watchSenderOrderTranscript_invalidJSONNoDuplicateBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not-json`))
	}))
	t.Cleanup(srv.Close)

	c := paycrest.NewClient(types.Config{
		BaseURL:      srv.URL,
		APIKey:       "test-key",
		HTTPTimeout:  5 * time.Second,
		MaxRespBytes: 1 << 20,
	})
	out, isErr := watchSenderOrderTranscript(t.Context(), c, types.WatchSenderOrderIn{
		ID:              "ord-1",
		PollIntervalSec: 2,
		MaxWaitSec:      10,
	}, "--- test ---", nil)
	if !isErr {
		t.Fatalf("expected isErr=true on invalid JSON, got:\n%s", out)
	}
	if count := strings.Count(out, "not-json"); count != 1 {
		t.Fatalf("expected raw body printed once, got count=%d:\n%s", count, out)
	}
}
