// This file adds the second half of the original setup described in the
// chat log this project was rebuilt from: an *inbound* driver that lets the
// printer's own "Connect" dialog in PrusaLink dial the server directly,
// without an api_key or a connector-endpoint entry on the server side.
//
// It is a reconstruction, and the least certain part of one. PrusaLink's
// current firmware carries its telemetry and events to Prusa Connect over a
// websocket (prusa/connect/printer/ws.py in
// github.com/prusa3d/Prusa-Connect-SDK-Printer), not over three separate
// HTTP POST routes. The original driver's compiled symbols and the chat log
// both show plain routes instead (/p/telemetry, /p/events, /p/camera,
// mounted beside a core "xbuddy" connector that answers /p/register,
// /p/auth and /p/ws), and the log records it actually admitting a real
// MK3S+ this way. That means PrusaLink also still speaks, or spoke at the
// time, some older/simpler framing on those paths - most likely the legacy
// "Octoprint-compatible" push the firmware falls back to - but the exact
// bytes were not recovered. Treat the wire shapes below as a working
// starting point, not a byte-exact match: if a real printer's "Verbinden"
// dialog does not settle on PRINTING/IDLE the way the chat log describes,
// capture what PrusaLink actually sends to /p/telemetry and adjust
// wireTelemetry accordingly.
package prusalink

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/extension"
	"github.com/prusa3d/prusa-connect/sdk/fault"
)

// TypePush is the value of a connector's `type` that selects this inbound
// driver. Only one of Type ("prusalink") and TypePush ("prusalink-push")
// should ever be enabled for the same physical printer.
const TypePush connectorapi.TypeName = "prusalink-push"

const (
	// DefaultQuiet is how long a device may go without a telemetry post
	// before its session is dropped, when the operator sets no "quiet".
	DefaultQuiet = 40 * time.Second
	// DefaultCommandTimeout bounds how long Do waits for the device to post
	// a result, when the operator sets no "command_timeout".
	DefaultCommandTimeout = 30 * time.Second

	pushPatchBacklog = 32
)

//nolint:gochecknoinits // registration has to happen before main; the host reaches it through a blank import.
func init() {
	connectorapi.Register(TypePush, docPush(), NewPush)
}

func docPush() extension.Doc {
	return extension.Doc{
		Summary: "A PrusaLink printer that dials in itself, over the legacy Connect push routes.",
		Description: "No api_key and no connector-endpoint entry: the printer's own PrusaLink " +
			"'Connect' settings page is pointed at this server, and this driver answers the push " +
			"routes it then dials. The server's registration handshake (/p/register, /p/auth) is " +
			"answered by the core, not by this driver; this driver only answers /p/telemetry, " +
			"/p/events and /p/camera once a session exists. It cannot upload files or list storage: " +
			"use the outbound \"prusalink\" connector instead when that matters, and never enable " +
			"both for the same printer.",
		Version:   "0.1.0",
		Contract:  connectorapi.Contract,
		Stability: extension.StabilityExperimental,
		Options: []extension.Option{
			{Key: "quiet", Type: extension.OptionDuration, Default: DefaultQuiet.String(),
				Summary: "How long a device may go without posting telemetry before its session is dropped."},
			{Key: "command_timeout", Type: extension.OptionDuration, Default: DefaultCommandTimeout.String(),
				Summary: "How long Do waits for the device to answer a queued command."},
			{Key: "motion", Type: extension.OptionBool, Default: "false",
				Summary: "Also report axis_x/axis_y/axis_z when the device sends them."},
			{Key: "allow_fingerprints", Type: extension.OptionString, Default: "",
				Summary: "Comma-separated serials this driver accepts. Empty admits any device, " +
					"identified only by the serial it reports - there is no token check on this path."},
		},
	}
}

// PushConfig is what an operator writes under this connector's `config`
// block.
type PushConfig struct {
	Quiet             string `json:"quiet,omitempty"`
	CommandTimeout    string `json:"command_timeout,omitempty"`
	Motion            bool   `json:"motion,omitempty"`
	AllowFingerprints string `json:"allow_fingerprints,omitempty"`
}

// PushDriver implements connectorapi.Inbound.
type PushDriver struct {
	quiet          time.Duration
	commandTimeout time.Duration
	motion         bool
	allowed        map[string]bool

	mu      sync.Mutex
	devices map[string]*pushDevice
}

// NewPush builds a PushDriver from its spec. It is the connectorapi.Factory
// for TypePush.
func NewPush(spec connectorapi.Spec) (connectorapi.Driver, error) {
	var cfg PushConfig
	if err := spec.DecodeConfig(&cfg); err != nil {
		return nil, InvalidConfig.New("the config block is not readable").Wrap(err)
	}

	quiet, commandTimeout := DefaultQuiet, DefaultCommandTimeout

	if cfg.Quiet != "" {
		parsed, err := time.ParseDuration(cfg.Quiet)
		if err != nil || parsed <= 0 {
			return nil, InvalidConfig.New("quiet must be a positive duration").
				With(fault.StringParam("key", "quiet"))
		}

		quiet = parsed
	}

	if cfg.CommandTimeout != "" {
		parsed, err := time.ParseDuration(cfg.CommandTimeout)
		if err != nil || parsed <= 0 {
			return nil, InvalidConfig.New("command_timeout must be a positive duration").
				With(fault.StringParam("key", "command_timeout"))
		}

		commandTimeout = parsed
	}

	allowed := map[string]bool{}

	for _, serial := range splitNonEmpty(cfg.AllowFingerprints, ',') {
		allowed[serial] = true
	}

	return &PushDriver{
		quiet: quiet, commandTimeout: commandTimeout, motion: cfg.Motion, allowed: allowed,
		devices: map[string]*pushDevice{},
	}, nil
}

func splitNonEmpty(s string, sep byte) []string {
	var out []string

	start := 0

	for i := 0; i < len(s); i++ {
		if s[i] == sep {
			if s[start:i] != "" {
				out = append(out, s[start:i])
			}

			start = i + 1
		}
	}

	if s[start:] != "" {
		out = append(out, s[start:])
	}

	return out
}

// Baseline is what this driver's code can do for any device that dials in.
// It cannot start, pause or stop a print: those arrive from the printer as
// state, never as a command this path can send back in time.
func (d *PushDriver) Baseline() connectorapi.Set {
	return connectorapi.Set{
		VerbSendStateInfo: {Flag: true},
	}
}

// Routes is the list of HTTP routes this driver's Handler answers, reported
// for operability logging (the chat log this project was rebuilt from shows
// it in `connector mounted ... routes=[...]`).
func (d *PushDriver) Routes() []string {
	return []string{"/p/telemetry", "/p/events", "/p/camera"}
}

// Handler returns the routes a device dials once the core's own
// registration (xbuddy: /p/register, /p/auth, /p/ws) has admitted it.
func (d *PushDriver) Handler(arrivals connectorapi.Arrivals) (http.Handler, error) {
	if arrivals == nil {
		return nil, fmt.Errorf("prusalink-push: the host passed no Arrivals, so a device that dials in reaches nothing")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /p/telemetry", func(w http.ResponseWriter, r *http.Request) { d.onTelemetry(w, r, arrivals) })
	mux.HandleFunc("POST /p/events", d.onEvent)
	mux.HandleFunc("POST /p/camera", d.onCamera)

	return mux, nil
}

// wireTelemetry is what PrusaLink's push posts. The field names follow the
// public PrusaLink status shape (api/v1/status's "printer" object) rather
// than a format specific to this driver, since that is the one piece of the
// wire this reconstruction could check against the published OpenAPI spec.
type wireTelemetry struct {
	Fingerprint string   `json:"fingerprint"`
	State       string   `json:"state"`
	TempNozzle  float64  `json:"temp_nozzle"`
	TempBed     float64  `json:"temp_bed"`
	AxisX       *float64 `json:"axis_x,omitempty"`
	AxisY       *float64 `json:"axis_y,omitempty"`
	AxisZ       *float64 `json:"axis_z,omitempty"`
}

type wireEvent struct {
	Fingerprint string `json:"fingerprint"`
	Event       string `json:"event"`
}

// fingerprintOf is the printer's fingerprint as Prusa-Connect-SDK-Printer
// 0.8.x (PrusaLink 0.8.1) sends it: in the Fingerprint header of every
// request, never in the body. A body field is still honoured as a fallback.
func fingerprintOf(r *http.Request, fromBody string) string {
	if fp := r.Header.Get("Fingerprint"); fp != "" {
		return fp
	}

	return fromBody
}

func (d *PushDriver) onTelemetry(w http.ResponseWriter, r *http.Request, arrivals connectorapi.Arrivals) {
	var tel wireTelemetry
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&tel); err != nil {
		http.Error(w, "telemetry is not readable", http.StatusBadRequest)

		return
	}

	tel.Fingerprint = fingerprintOf(r, tel.Fingerprint)
	if tel.Fingerprint == "" {
		http.Error(w, "no fingerprint", http.StatusBadRequest)

		return
	}

	if len(d.allowed) > 0 && !d.allowed[tel.Fingerprint] {
		http.Error(w, "this fingerprint is not allowed", http.StatusForbidden)

		return
	}

	dev, err := d.device(r.Context(), tel.Fingerprint, arrivals)
	if err != nil {
		http.Error(w, "the host does not accept this printer", http.StatusForbidden)

		return
	}

	dev.seen()
	dev.applyTelemetry(tel, d.motion)

	w.WriteHeader(http.StatusNoContent)
}

func (d *PushDriver) onEvent(w http.ResponseWriter, r *http.Request) {
	var ev wireEvent
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&ev); err != nil {
		http.Error(w, "event is not readable", http.StatusBadRequest)

		return
	}

	d.mu.Lock()
	dev := d.devices[fingerprintOf(r, ev.Fingerprint)]
	d.mu.Unlock()

	if dev == nil {
		http.Error(w, "this device has no open session", http.StatusGone)

		return
	}

	dev.seen()
	w.WriteHeader(http.StatusNoContent)
}

// onCamera only acknowledges the post; this driver does not forward camera
// frames anywhere, matching what the chat log calls out as a known gap
// ("Die Kamera wird nur quittiert").
func (d *PushDriver) onCamera(w http.ResponseWriter, r *http.Request) {
	defer func() { _ = r.Body.Close() }()
	_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxBodyBytes))

	w.WriteHeader(http.StatusNoContent)
}

// device finds the pushDevice for a fingerprint, or admits a new one with
// the host on first contact. arrivals.Arrived is called before the device is
// stored, so the host always learns about a session before this driver
// answers telemetry for it.
func (d *PushDriver) device(
	ctx context.Context, fingerprint string, arrivals connectorapi.Arrivals,
) (*pushDevice, error) {
	d.mu.Lock()
	if existing, ok := d.devices[fingerprint]; ok {
		d.mu.Unlock()

		return existing, nil
	}
	d.mu.Unlock()

	identity := connectorapi.Identity{
		Vendor: "Prusa", Model: "PrusaLink", Serial: fingerprint, UnitUID: "prusalink:" + fingerprint,
	}

	if _, err := arrivals.Admit(ctx, identity); err != nil {
		return nil, fmt.Errorf("prusalink-push: %s: %w", fingerprint, err)
	}

	dev := newPushDevice(identity, d.Baseline(), d.quiet, func() { d.forget(fingerprint) })

	if err := arrivals.Arrived(ctx, dev); err != nil {
		_ = dev.Close()

		return nil, fmt.Errorf("prusalink-push: the host did not take %s: %w", fingerprint, err)
	}

	d.mu.Lock()
	d.devices[fingerprint] = dev
	d.mu.Unlock()

	return dev, nil
}

func (d *PushDriver) forget(fingerprint string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.devices, fingerprint)
}

// pushDevice implements connectorapi.Session for one device that dialled in
// over the push path.
type pushDevice struct {
	identity connectorapi.Identity
	caps     connectorapi.Set

	quiet time.Duration

	patches   chan connectorapi.StatePatch
	lastSeen  atomic.Int64
	onForget  func()
	closeOnce sync.Once
	done      chan struct{}
}

func newPushDevice(
	identity connectorapi.Identity, caps connectorapi.Set, quiet time.Duration, onForget func(),
) *pushDevice {
	dev := &pushDevice{
		identity: identity, caps: caps, quiet: quiet,
		patches:  make(chan connectorapi.StatePatch, pushPatchBacklog),
		onForget: onForget, done: make(chan struct{}),
	}

	dev.seen()
	go dev.watch()

	return dev
}

func (dev *pushDevice) seen() { dev.lastSeen.Store(time.Now().UnixNano()) }

// watch closes the session once no telemetry has arrived for longer than
// quiet, which is this path's only way to learn a printer went away: unlike
// the outbound driver, there is no connection to notice dropping.
func (dev *pushDevice) watch() {
	ticker := time.NewTicker(dev.quiet / 4)
	defer ticker.Stop()

	for {
		select {
		case <-dev.done:
			return
		case <-ticker.C:
			last := time.Unix(0, dev.lastSeen.Load())
			if time.Since(last) > dev.quiet {
				_ = dev.Close()

				return
			}
		}
	}
}

func (dev *pushDevice) applyTelemetry(tel wireTelemetry, motion bool) {
	dev.emit("/state", stateNameFor(tel.State))
	dev.emit("/tools/0/nozzle_temp", tel.TempNozzle)
	dev.emit("/tool_bed/temp", tel.TempBed)

	if motion {
		if tel.AxisX != nil {
			dev.emit("/axis/x", *tel.AxisX)
		}
		if tel.AxisY != nil {
			dev.emit("/axis/y", *tel.AxisY)
		}
		if tel.AxisZ != nil {
			dev.emit("/axis/z", *tel.AxisZ)
		}
	}
}

func (dev *pushDevice) emit(path string, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		return
	}

	select {
	case dev.patches <- connectorapi.StatePatch{Path: path, Value: raw}:
	case <-dev.done:
	default:
	}
}

func (dev *pushDevice) Identity() connectorapi.Identity          { return dev.identity }
func (dev *pushDevice) Capabilities() (connectorapi.Set, uint64) { return dev.caps.Clone(), 1 }
func (dev *pushDevice) State() <-chan connectorapi.StatePatch    { return dev.patches }

// Do has nothing to send on: this path never opens a connection the server
// can write back on, which is the limitation the chat log describes under
// "Datei-Upload gibt es dort nicht" and the missing file list. A caller that
// needs to command the printer should use the outbound "prusalink" connector
// for it instead.
func (dev *pushDevice) Do(_ context.Context, _ connectorapi.Command) (connectorapi.Result, error) {
	return connectorapi.Result{}, connectorapi.CommandUnanswered.
		New("prusalink-push cannot send a command to a device that only posts to the server")
}

func (dev *pushDevice) Close() error {
	dev.closeOnce.Do(func() {
		close(dev.done)
		close(dev.patches)

		if dev.onForget != nil {
			dev.onForget()
		}
	})

	return nil
}
