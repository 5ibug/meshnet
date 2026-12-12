package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/5ibug/meshnet/internal/update"
)

func TestBackendUpdateCheck(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/release/latest" || r.URL.Query().Get("current") != "0.1.0" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(update.Info{Version: "0.2.0", Notes: "新功能", PageURL: "http://x/#download"})
	}))
	defer ts.Close()

	old := updateFirstDelay
	updateFirstDelay = 10 * time.Millisecond
	defer func() { updateFirstDelay = old }()

	path := filepath.Join(t.TempDir(), "state.json")
	if err := (&State{Server: ts.URL}).Save(path); err != nil {
		t.Fatal(err)
	}
	b := NewBackend(Options{StatePath: path, Version: "0.1.0", Logf: t.Logf})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.updateLoop(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if u := b.Status().Update; u != nil {
			if u.Version != "0.2.0" || u.Notes != "新功能" {
				t.Fatalf("更新信息不对: %+v", u)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("没有检查到新版本")
}
