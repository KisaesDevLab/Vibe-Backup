package b2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func probeServer(t *testing.T, listBack bool) (*httptest.Server, *[]string) {
	t.Helper()
	var uploaded []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/upload") {
			if r.Header.Get("Authorization") != "up-tok" || len(r.Header.Get("X-Bz-Content-Sha1")) != 40 || r.ContentLength <= 0 {
				w.WriteHeader(400)
				return
			}
			uploaded = append(uploaded, r.Header.Get("X-Bz-File-Name"))
			json.NewEncoder(w).Encode(map[string]any{})
			return
		}
		op := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		switch op {
		case "b2_authorize_account":
			json.NewEncoder(w).Encode(map[string]any{"accountId": "a", "authorizationToken": "t", "apiUrl": srv.URL})
		case "b2_get_upload_url":
			if body["bucketId"] != "bkt1" {
				w.WriteHeader(400)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"uploadUrl": srv.URL + "/upload", "authorizationToken": "up-tok"})
		case "b2_list_file_names":
			files := []any{}
			if listBack {
				for _, u := range uploaded {
					if strings.HasPrefix(u, body["prefix"].(string)) {
						files = append(files, map[string]any{"fileName": u})
					}
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"files": files})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &uploaded
}

func TestProbeWriteList(t *testing.T) {
	srv, up := probeServer(t, true)
	c := New(srv.URL)
	if err := c.Authorize(context.Background(), "k", "s"); err != nil {
		t.Fatal(err)
	}
	if err := c.ProbeWriteList(context.Background(), "bkt1", "Firm ID/1"); err != nil {
		t.Fatal(err)
	}
	if len(*up) != 1 || !strings.HasPrefix((*up)[0], ProbePrefix+"firm-id-1-") {
		t.Fatalf("probe name: %v", *up)
	}
}

func TestProbeFailsWhenListMissesIt(t *testing.T) {
	srv, _ := probeServer(t, false)
	c := New(srv.URL)
	c.Authorize(context.Background(), "k", "s")
	if err := c.ProbeWriteList(context.Background(), "bkt1", "x"); err == nil || !strings.Contains(err.Error(), "list it back") {
		t.Fatalf("want list-back failure, got %v", err)
	}
}
