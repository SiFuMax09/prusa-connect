package prusalink

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

// fakePrusaLink answers just enough of the real API for Connect, one status
// poll and a file listing to succeed.
func fakePrusaLink(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/v1/info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "MuadDib", "serial": "CZPX0000X000XK00000"})
	})
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"api": "2.0.0", "version": "1.0.0", "printer": "MK3S", "text": "PrusaLink",
			"firmware": "3.14.1",
		})
	})
	mux.HandleFunc("GET /api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"printer": map[string]any{"state": "IDLE", "temp_nozzle": 25.1, "temp_bed": 24.0},
		})
	})
	mux.HandleFunc("GET /api/v1/storage", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"storage_list": []map[string]any{
				{"type": "LOCAL", "path": "/local", "available": true, "free_space": 1000},
			},
		})
	})

	return httptest.NewServer(mux)
}

func TestOutboundConnectAndPoll(t *testing.T) {
	srv := fakePrusaLink(t)
	defer srv.Close()

	d := NewDriver(2*time.Second, 50*time.Millisecond)

	profile := d.Baseline()

	session, err := d.Connect(context.Background(), connectorapi.Endpoint{Address: srv.URL}, profile)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	id := session.Identity()
	if id.Serial != "CZPX0000X000XK00000" {
		t.Fatalf("unexpected serial: %+v", id)
	}

	select {
	case patch, ok := <-session.State():
		if !ok {
			t.Fatal("state channel closed before any patch")
		}

		if patch.Path == "" {
			t.Fatal("empty patch path")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no state patch within 2s")
	}

	storages, err := sessionStorages(t, session)
	if err != nil {
		t.Fatalf("Storages: %v", err)
	}

	if len(storages) != 1 || storages[0].ReadOnly {
		t.Fatalf("unexpected storages: %+v", storages)
	}
}

// sessionStorages type-asserts to connectorapi.Filesystem the way the host
// does, rather than depending on the concrete *Session type.
func sessionStorages(t *testing.T, s connectorapi.Session) ([]connectorapi.Storage, error) {
	t.Helper()

	fs, ok := s.(connectorapi.Filesystem)
	if !ok {
		t.Fatal("Session does not implement connectorapi.Filesystem")
	}

	return fs.Storages(context.Background())
}

func TestBaselineIsPure(t *testing.T) {
	d := NewDriver(0, 0)

	a := d.Baseline()
	a[VerbStartPrint] = connectorapi.Value{}

	b := d.Baseline()
	if !b[VerbStartPrint].Flag {
		t.Fatal("Baseline is not pure: mutating one call's result changed the next")
	}
}

func TestPushRegistersAndAdmits(t *testing.T) {
	driver, err := NewPush(connectorapi.Spec{Type: TypePush})
	if err != nil {
		t.Fatalf("NewPush: %v", err)
	}

	inbound, ok := driver.(connectorapi.Inbound)
	if !ok {
		t.Fatal("PushDriver does not implement connectorapi.Inbound")
	}

	admitted := make(chan connectorapi.Session, 1)
	arrivals := fakeArrivals{admit: func(context.Context, connectorapi.Identity) (connectorapi.Set, error) {
		return inbound.Baseline(), nil
	}, arrived: func(_ context.Context, s connectorapi.Session) error {
		admitted <- s

		return nil
	}}

	handler, err := inbound.Handler(arrivals)
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}

	srv := httptest.NewServer(handler)
	defer srv.Close()

	body, err := json.Marshal(map[string]any{
		"fingerprint": "CZPX1111X111XK11111", "state": "PRINTING", "temp_nozzle": 210.0,
	})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}

	resp, err := http.Post(srv.URL+"/p/telemetry", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /p/telemetry: %v", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("unexpected status: %s", resp.Status)
	}

	select {
	case <-admitted:
	case <-time.After(2 * time.Second):
		t.Fatal("device was never admitted")
	}
}

// TestPushAcceptsSDKHeaderFingerprint posts telemetry the way
// Prusa-Connect-SDK-Printer 0.8.1 does: fingerprint and token in headers, a
// body carrying only the state and readings.
func TestPushAcceptsSDKHeaderFingerprint(t *testing.T) {
	driver, err := NewPush(connectorapi.Spec{Type: TypePush})
	if err != nil {
		t.Fatalf("NewPush: %v", err)
	}

	inbound := driver.(connectorapi.Inbound)
	admitted := make(chan connectorapi.Session, 1)
	arrivals := fakeArrivals{admit: func(context.Context, connectorapi.Identity) (connectorapi.Set, error) {
		return inbound.Baseline(), nil
	}, arrived: func(_ context.Context, s connectorapi.Session) error {
		admitted <- s

		return nil
	}}

	handler, err := inbound.Handler(arrivals)
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}

	srv := httptest.NewServer(handler)
	defer srv.Close()

	for _, path := range []string{"/p/telemetry", "/p/events"} {
		body := `{"state": "IDLE", "temp_nozzle": 18.6, "temp_bed": 18.0}`
		if path == "/p/events" {
			body = `{"event": "INFO", "source": "WUI", "data": {}, "state": "IDLE"}`
		}

		req, err := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader([]byte(body)))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Fingerprint", "d1f0a0c2b3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0")
		req.Header.Set("Token", "SOMETOKEN")
		req.Header.Set("Timestamp", "1733140000.3")
		req.Header.Set("User-Agent", "Prusa-Connect-SDK-Printer/0.8.1")
		req.Header.Set("User-Agent-Printer", "1.3.1")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("POST %s: unexpected status %s", path, resp.Status)
		}
	}

	select {
	case <-admitted:
	case <-time.After(2 * time.Second):
		t.Fatal("device was never admitted")
	}
}

type fakeArrivals struct {
	admit   func(context.Context, connectorapi.Identity) (connectorapi.Set, error)
	arrived func(context.Context, connectorapi.Session) error
}

func (f fakeArrivals) Admit(ctx context.Context, id connectorapi.Identity) (connectorapi.Set, error) {
	return f.admit(ctx, id)
}

func (f fakeArrivals) Arrived(ctx context.Context, s connectorapi.Session) error {
	return f.arrived(ctx, s)
}
