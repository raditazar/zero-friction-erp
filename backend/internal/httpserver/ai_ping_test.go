package httpserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The shortcut's "Uji koneksi" must succeed without an amount, a database or Gemini.
func TestExtractTransactionPing(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/ai/extract-transaction", bytes.NewBufferString(`{"ping":true}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	s.handleAIExtractTransaction(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.Code, resp.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil || body["ping"] != true {
		t.Fatalf("unexpected body %q", resp.Body.String())
	}
}
