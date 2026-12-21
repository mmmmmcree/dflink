package ipc

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

func TestIPCAuthAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/ping", func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"ok": "pong"})
	})

	srv, err := NewServer(dir, "master", 0, mux)
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	defer srv.Close()

	// Unauthenticated request must fail with 401.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v1/ping", srv.Info().Port))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}

	// Authenticated client succeeds.
	cli, err := NewClient(dir, "master")
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	if err := cli.Get(context.Background(), "/v1/ping", &out); err != nil {
		t.Fatal(err)
	}
	if out["ok"] != "pong" {
		t.Fatalf("unexpected response: %+v", out)
	}
}
