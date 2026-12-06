package mcpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/paycrest/paycrest/sender-mcp/paycrest"
	"github.com/paycrest/paycrest/sender-mcp/types"
)

func Test_isValidJSONObject(t *testing.T) {
	t.Parallel()
	for _, valid := range []string{`{"a":1}`, `{}`} {
		if !isValidJSONObject([]byte(valid)) {
			t.Fatalf("expected valid JSON object for %q", valid)
		}
	}
	for _, invalid := range []string{"", "   ", `[]`, `"abc"`, `123`, `null`, `{bad`} {
		if isValidJSONObject([]byte(invalid)) {
			t.Fatalf("expected invalid JSON object for %q", invalid)
		}
	}
}

func Test_RegisterTools_annotationsAndVerifyAccount(t *testing.T) {
	t.Parallel()

	var gotAPIKey string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/verify-account" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotAPIKey = r.Header.Get("API-Key")
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			// t.Fatalf must not be called from the server goroutine.
			t.Errorf("read body: %v", err)
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"accountName":"JANE DOE"}}`))
	}))
	t.Cleanup(srv.Close)

	client := paycrest.NewClient(types.Config{
		BaseURL:      srv.URL,
		APIKey:       "test-key",
		HTTPTimeout:  5 * time.Second,
		MaxRespBytes: 1 << 20,
	})
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	RegisterTools(s, client, types.Config{BaseURL: srv.URL, APIKey: "test-key"})

	t1, t2 := mcp.NewInMemoryTransports()
	ctx := t.Context()
	ss, err := s.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer ss.Close()

	mc := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0.0.1"}, nil)
	cs, err := mc.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()

	listRes, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != 10 {
		t.Fatalf("expected 10 tools, got %d", len(listRes.Tools))
	}

	readOnlyTools := map[string]bool{
		"paycrest_get_currencies":     true,
		"paycrest_get_institutions":   true,
		"paycrest_get_tokens":         true,
		"paycrest_get_pubkey":         true,
		"paycrest_get_rates":          true,
		"paycrest_verify_account":     true,
		"paycrest_list_sender_orders": true,
		"paycrest_watch_sender_order": true,
		"paycrest_get_sender_order":   true,
	}
	seen := make(map[string]bool)
	for _, tool := range listRes.Tools {
		seen[tool.Name] = true
		if tool.Annotations == nil {
			t.Fatalf("tool %s missing Annotations", tool.Name)
		}
		if readOnlyTools[tool.Name] {
			if !tool.Annotations.ReadOnlyHint {
				t.Fatalf("tool %s expected ReadOnlyHint=true", tool.Name)
			}
			continue
		}
		if tool.Name != "paycrest_create_order" {
			t.Fatalf("unexpected tool %s", tool.Name)
		}
		if tool.Annotations.ReadOnlyHint {
			t.Fatalf("paycrest_create_order expected ReadOnlyHint=false")
		}
		schemaBytes, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal InputSchema: %v", err)
		}
		schemaText := string(schemaBytes)
		for _, field := range []string{`"amount"`, `"source"`, `"destination"`} {
			if !strings.Contains(schemaText, field) {
				t.Fatalf("expected %s in paycrest_create_order InputSchema: %s", field, schemaText)
			}
		}
	}
	for name := range readOnlyTools {
		if !seen[name] {
			t.Fatalf("missing tool %s", name)
		}
	}
	if !seen["paycrest_create_order"] {
		t.Fatal("missing paycrest_create_order")
	}

	okRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "paycrest_verify_account",
		Arguments: map[string]any{
			"institution":       "SAFAKEPC",
			"accountIdentifier": "0712345678",
			"metadata": map[string]any{
				"channel":        "Paybill",
				"businessNumber": "123456",
			},
		},
	})
	if err != nil {
		t.Fatalf("CallTool verify_account: %v", err)
	}
	if okRes.IsError {
		t.Fatalf("expected IsError=false, got content=%#v", okRes.Content)
	}
	if gotAPIKey != "test-key" {
		t.Fatalf("expected API-Key header test-key, got %q", gotAPIKey)
	}
	var gotPayload types.VerifyAccountIn
	if err := json.Unmarshal(gotBody, &gotPayload); err != nil {
		t.Fatalf("unmarshal server body: %v (raw=%s)", err, string(gotBody))
	}
	if gotPayload.Institution != "SAFAKEPC" || gotPayload.AccountIdentifier != "0712345678" || gotPayload.Metadata == nil || gotPayload.Metadata.Channel != "Paybill" || gotPayload.Metadata.BusinessNumber != "123456" {
		t.Fatalf("unexpected payload: %+v", gotPayload)
	}
	tc, ok := okRes.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(tc.Text, "JANE DOE") {
		t.Fatalf("unexpected response content: %#v", okRes.Content)
	}

	errRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "paycrest_verify_account",
		Arguments: map[string]any{
			"institution":       "   ",
			"accountIdentifier": "0712345678",
		},
	})
	if err != nil {
		t.Fatalf("CallTool verify_account missing institution: %v", err)
	}
	if !errRes.IsError {
		t.Fatalf("expected IsError=true when institution is missing")
	}
}
