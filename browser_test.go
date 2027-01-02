package mosaic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

func TestBrowserCRUDForkLiveViewComputerAndAxTree(t *testing.T) {
	var listCalls int
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/browsers":
			if r.Header.Get("Idempotency-Key") == "" {
				t.Error("expected Idempotency-Key on POST /v1/browsers")
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["vcpu"] != float64(2) || body["region"] != "us-west" {
				t.Errorf("unexpected create body: %#v", body)
			}
			_ = json.NewEncoder(w).Encode(BrowserInfo{
				ID:       "br-1",
				Status:   "live",
				VCPU:     2,
				MemoryMB: 4096,
				Region:   "us-west",
				CDPURL:   "wss://edge/v1/browsers/br-1/cdp?token=short",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/browsers/br-1":
			_ = json.NewEncoder(w).Encode(BrowserInfo{ID: "br-1", Status: "live", VCPU: 2})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/browsers":
			listCalls++
			if r.URL.Query().Get("cursor") == "" {
				_ = json.NewEncoder(w).Encode(BrowserPage{
					Browsers:   []BrowserInfo{{ID: "br-1", Status: "live"}},
					NextCursor: "cur-2",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(BrowserPage{
				Browsers: []BrowserInfo{{ID: "br-2", Status: "live"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/browsers/br-1/pause":
			_ = json.NewEncoder(w).Encode(BrowserInfo{ID: "br-1", Status: "paused"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/browsers/br-1/resume":
			_ = json.NewEncoder(w).Encode(BrowserInfo{ID: "br-1", Status: "live"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/browsers/br-1/fork":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["count"] != float64(2) {
				t.Errorf("fork count = %v", body["count"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"children": []BrowserInfo{
					{ID: "br-child-1", Status: "live"},
					{ID: "br-child-2", Status: "live"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/browsers/br-1/live-view":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["mode"] != "control" {
				t.Errorf("live-view mode = %v", body["mode"])
			}
			_ = json.NewEncoder(w).Encode(BrowserLiveView{
				BrowserID:        "br-1",
				Mode:             "control",
				CanControl:       true,
				Token:            "lv-tok",
				JTI:              "jti-1",
				ExpiresInSeconds: 300,
				LiveViewURL:      "https://live.mosaicos.com/br-1?token=lv-tok",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/browsers/br-1/computer/action":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["action"] != "click" {
				t.Errorf("action = %v", body["action"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "screenshot_base64": "AAAA"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/browsers/br-1/computer/axtree":
			if r.URL.Query().Get("max_refs") != "50" {
				t.Errorf("max_refs = %q", r.URL.Query().Get("max_refs"))
			}
			_ = json.NewEncoder(w).Encode(BrowserAccessibilityTree{
				BrowserID: "br-1",
				RefCount:  1,
				Refs: []BrowserAccessibilityRef{
					{Ref: "e1", Role: "button", Name: "Submit", Bounds: &BrowserAccessibilityBounds{X: 10, Y: 20, Width: 80, Height: 30}},
				},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/browsers/br-1":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/browsers/already-gone":
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))

	ctx := context.Background()
	ttl := 600
	br, err := client.CreateBrowser(ctx, CreateBrowserOptions{
		VCPU:       2,
		MemoryMB:   4096,
		TTLSeconds: &ttl,
		Region:     "us-west",
		Egress:     &BrowserEgressOptions{Mode: "pooled", Sticky: BoolPtr(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if br.ID != "br-1" || br.Status != "live" {
		t.Fatalf("CreateBrowser = %#v", br)
	}
	if br.CDPHeaders().Get("Authorization") != "Bearer msk_test" {
		t.Fatalf("CDPHeaders = %#v", br.CDPHeaders())
	}

	got, err := client.GetBrowser(ctx, "br-1")
	if err != nil || got.ID != "br-1" {
		t.Fatalf("GetBrowser = (%#v, %v)", got, err)
	}

	all, err := client.ListBrowsers(ctx, ListBrowsersOptions{Status: "live", Limit: 1})
	if err != nil || len(all) != 2 || listCalls != 2 {
		t.Fatalf("ListBrowsers = (%#v, %v), calls=%d", all, err, listCalls)
	}

	if err := br.Pause(ctx); err != nil || br.Status != "paused" {
		t.Fatalf("Pause = (%v, %q)", err, br.Status)
	}
	if err := br.Resume(ctx); err != nil || br.Status != "live" {
		t.Fatalf("Resume = (%v, %q)", err, br.Status)
	}

	children, err := client.ForkBrowser(ctx, "br-1", ForkBrowserOptions{Count: 2})
	if err != nil || len(children) != 2 || children[0].ID != "br-child-1" {
		t.Fatalf("ForkBrowser = (%#v, %v)", children, err)
	}

	lv, err := client.BrowserLiveView(ctx, "br-1", BrowserLiveViewOptions{Mode: "control"})
	if err != nil || !lv.CanControl || lv.Token != "lv-tok" {
		t.Fatalf("BrowserLiveView = (%#v, %v)", lv, err)
	}

	actRes, err := client.BrowserComputerAction(ctx, "br-1", map[string]any{"action": "click", "x": 10, "y": 20})
	if err != nil || actRes["ok"] != true {
		t.Fatalf("BrowserComputerAction = (%#v, %v)", actRes, err)
	}

	tree, err := client.BrowserAxTree(ctx, "br-1", BrowserAxTreeOptions{MaxRefs: 50})
	if err != nil || tree.RefCount != 1 || tree.Refs[0].Ref != "e1" {
		t.Fatalf("BrowserAxTree = (%#v, %v)", tree, err)
	}

	if err := br.Delete(ctx); err != nil || br.Status != "released" {
		t.Fatalf("Delete = (%v, %q)", err, br.Status)
	}
	if err := client.DeleteBrowser(ctx, "already-gone"); err != nil {
		t.Fatalf("DeleteBrowser 404 should be idempotent, got %v", err)
	}
}

func TestBrowserValidationErrors(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected HTTP call to %s", r.URL.Path)
	}))
	ctx := context.Background()
	for _, bad := range []string{"", " ", ".", ".."} {
		if _, err := client.GetBrowser(ctx, bad); err == nil {
			t.Fatalf("expected error for browser ID %q", bad)
		}
		if err := client.DeleteBrowser(ctx, bad); err == nil {
			t.Fatalf("expected error for DeleteBrowser ID %q", bad)
		}
	}
	if _, err := client.BrowserComputerAction(ctx, "br-1", nil); err == nil {
		t.Fatal("expected error for nil computer action")
	}

	notFoundClient := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"not_found","message":"no such browser"}`, http.StatusNotFound)
	}))
	if _, err := notFoundClient.GetBrowser(ctx, "br-missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
