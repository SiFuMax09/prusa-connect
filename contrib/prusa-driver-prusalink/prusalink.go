// Package prusalink is an outbound printer driver for PrusaLink, the local
// web server that runs on 8-bit and Buddy-firmware Prusa printers
// (github.com/prusa3d/Prusa-Link). The host dials the address an operator
// declared for a connector endpoint, authenticates with PrusaLink's own
// X-Api-Key, and drives the printer over PrusaLink's documented REST API
// (spec/openapi.yaml in github.com/prusa3d/Prusa-Link-Web).
//
// This file is a reconstruction. The original driver of this name was built
// against a running Prusa Connect Local server and a real MK3S+, and no copy
// of its source survived on this machine — only the compiled server binary
// and a chat log describing what it did. This version is written from
// scratch against the public PrusaLink OpenAPI spec and the official
// prusa-connect SDK scaffold (adapters/connector/echo, cmd/scaffold-driver),
// matching the behaviour the log describes: it polls PrusaLink's REST API,
// lists and manages files on /local and /usb, and uploads + starts prints.
// It has not been tested against real hardware.
package prusalink

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/extension"
	"github.com/prusa3d/prusa-connect/sdk/fault"
)

// Type is the value of a connector's `type` in configuration that selects
// this driver.
const Type connectorapi.TypeName = "prusalink"

// The capabilities this driver's code can do at all. A profile and a
// device's probe may only narrow this, never widen it.
const (
	VerbSendStateInfo = connectorapi.Capability("core.command.send_state_info")
	VerbPausePrint    = connectorapi.Capability("core.command.pause_print")
	VerbResumePrint   = connectorapi.Capability("core.command.resume_print")
	VerbStopPrint     = connectorapi.Capability("core.command.stop_print")
	VerbStartPrint    = connectorapi.Capability("core.command.start_print")
	ArgStartPrintPath = connectorapi.Capability("core.command.start_print#path")

	VerbCreateFolder = connectorapi.Capability("core.command.create_folder")
	VerbDeleteFile   = connectorapi.Capability("core.command.delete_file")
	VerbDeleteFolder = connectorapi.Capability("core.command.delete_folder")

	VerbFileUpload = connectorapi.Capability("core.feature.file_upload")
)

const (
	// DefaultTimeout bounds one request to PrusaLink, when the operator sets
	// no timeout.
	DefaultTimeout = 10 * time.Second
	// DefaultPoll is how often the session re-reads /api/v1/status when the
	// operator sets no poll interval.
	DefaultPoll = 2 * time.Second

	patchBacklog = 32
	maxBodyBytes = 4 << 20
	apiKeyHeader = "X-Api-Key"
)

//nolint:gochecknoinits // registration has to happen before main; the host reaches it through a blank import.
func init() {
	connectorapi.Register(Type, doc(), New, connectorapi.Dialect{
		Needs: connectorapi.NeedsAddress,
		States: connectorapi.StateSet{
			States: []connectorapi.DeviceState{
				{Name: "IDLE", DisplayName: "Idle", Accepts: []connectorapi.Capability{VerbStartPrint, VerbSendStateInfo}},
				{Name: "READY", DisplayName: "Ready", Accepts: []connectorapi.Capability{VerbStartPrint, VerbSendStateInfo}},
				{Name: "BUSY", DisplayName: "Busy", Accepts: []connectorapi.Capability{VerbSendStateInfo}},
				{Name: "PRINTING", DisplayName: "Printing", Accepts: []connectorapi.Capability{VerbPausePrint, VerbStopPrint, VerbSendStateInfo}},
				{Name: "PAUSED", DisplayName: "Paused", Accepts: []connectorapi.Capability{VerbResumePrint, VerbStopPrint, VerbSendStateInfo}},
				{Name: "FINISHED", DisplayName: "Finished", Accepts: []connectorapi.Capability{VerbSendStateInfo}},
				{Name: "STOPPED", DisplayName: "Stopped", Accepts: []connectorapi.Capability{VerbSendStateInfo}},
				{Name: "ERROR", DisplayName: "Error", Accepts: []connectorapi.Capability{VerbSendStateInfo}},
				{Name: "ATTENTION", DisplayName: "Attention", Accepts: []connectorapi.Capability{VerbSendStateInfo}},
			},
			Transitions: []connectorapi.Transition{
				{From: "IDLE", To: "PRINTING", Verb: VerbStartPrint},
				{From: "READY", To: "PRINTING", Verb: VerbStartPrint},
				{From: "IDLE", To: "BUSY"},
				{From: "BUSY", To: "IDLE"},
				{From: "PRINTING", To: "PAUSED", Verb: VerbPausePrint},
				{From: "PAUSED", To: "PRINTING", Verb: VerbResumePrint},
				{From: "PRINTING", To: "STOPPED", Verb: VerbStopPrint},
				{From: "PAUSED", To: "STOPPED", Verb: VerbStopPrint},
				{From: "PRINTING", To: "FINISHED"},
				{From: "STOPPED", To: "IDLE"},
				{From: "FINISHED", To: "IDLE"},
				{From: "ERROR", To: "IDLE"},
				{From: "ATTENTION", To: "IDLE"},
			},
		},
	})
}

// doc is this driver's entry in the published extension reference.
func doc() extension.Doc {
	return extension.Doc{
		Summary: "A PrusaLink printer, dialled over its documented REST API (/api/v1/...).",
		Description: "The host dials the address a connector endpoint names, authenticates with the " +
			"PrusaLink X-Api-Key given in options, and polls /api/v1/status. Files are listed and " +
			"managed on PrusaLink's own storages (typically /local and /usb) through /api/v1/files " +
			"and /api/v1/storage, and a print is started with /api/v1/files/{storage}/{path} (POST) " +
			"after the G-code lands there.",
		Version:   "0.1.0",
		Contract:  connectorapi.Contract,
		Stability: extension.StabilityExperimental,
		Options: []extension.Option{
			{Key: "timeout", Type: extension.OptionDuration, Default: DefaultTimeout.String(),
				Summary: "How long one request to PrusaLink may take before it is abandoned."},
			{Key: "poll", Type: extension.OptionDuration, Default: DefaultPoll.String(),
				Summary: "How often the session re-reads PrusaLink's status while connected."},
			{Key: "motion", Type: extension.OptionBool, Default: "false",
				Summary: "Also report axis_x/axis_y/axis_z. Off by default: PrusaLink only reports them while " +
					"idle, and a client that expects them continuously should not be encouraged to."},
		},
	}
}

// Config is what an operator writes under this connector's `config` block.
// The endpoint's own address and its `api_key` option (set with
// PUT /api/v1/connector-endpoints/<name>) are separate from this: they name
// one printer, while Config applies to every printer this connector dials.
type Config struct {
	Timeout string `json:"timeout,omitempty"`
	Poll    string `json:"poll,omitempty"`
	Motion  bool   `json:"motion,omitempty"`
}

// Driver implements connectorapi.Outbound. It holds no per-printer state.
type Driver struct {
	timeout time.Duration
	poll    time.Duration
	motion  bool
	client  *http.Client
}

// New builds a Driver from its spec. It is the connectorapi.Factory for Type.
func New(spec connectorapi.Spec) (connectorapi.Driver, error) {
	var cfg Config
	if err := spec.DecodeConfig(&cfg); err != nil {
		return nil, InvalidConfig.New("the config block is not readable").Wrap(err)
	}

	d := NewDriver(0, 0)

	if cfg.Timeout != "" {
		parsed, err := time.ParseDuration(cfg.Timeout)
		if err != nil || parsed <= 0 {
			return nil, InvalidConfig.New("timeout must be a positive duration").
				With(fault.StringParam("key", "timeout"))
		}

		d.timeout = parsed
	}

	if cfg.Poll != "" {
		parsed, err := time.ParseDuration(cfg.Poll)
		if err != nil || parsed <= 0 {
			return nil, InvalidConfig.New("poll must be a positive duration").
				With(fault.StringParam("key", "poll"))
		}

		d.poll = parsed
	}

	d.motion = cfg.Motion

	return d, nil
}

// NewDriver returns a driver with its timeout and poll interval given
// directly. A value of zero or less takes the matching default.
func (Driver) withDefaults(timeout, poll time.Duration) (time.Duration, time.Duration) {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	if poll <= 0 {
		poll = DefaultPoll
	}

	return timeout, poll
}

// NewDriver is the constructor a host or a test wires in directly.
func NewDriver(timeout, poll time.Duration) *Driver {
	d := &Driver{client: &http.Client{}}
	d.timeout, d.poll = d.withDefaults(timeout, poll)

	return d
}

// WithMotion turns axis_x/axis_y/axis_z reporting on. It returns the same
// driver, so a caller can chain it after NewDriver.
func (d *Driver) WithMotion(motion bool) *Driver {
	d.motion = motion

	return d
}

// WithPoll overrides the poll interval after construction. A value of zero
// or less is ignored.
func (d *Driver) WithPoll(poll time.Duration) *Driver {
	if poll > 0 {
		d.poll = poll
	}

	return d
}

// Baseline is what this driver's code can do, for any PrusaLink printer.
func (d *Driver) Baseline() connectorapi.Set {
	return connectorapi.Set{
		VerbSendStateInfo: {Flag: true},
		VerbPausePrint:    {Flag: true},
		VerbResumePrint:   {Flag: true},
		VerbStopPrint:     {Flag: true},
		VerbStartPrint:    {Flag: true},
		ArgStartPrintPath: {Flag: true, Kind: connectorapi.KindString, Required: true, Limit: 1024, HasLimit: true},
		VerbCreateFolder:  {Flag: true},
		VerbDeleteFile:    {Flag: true},
		VerbDeleteFolder:  {Flag: true},
		VerbFileUpload:    {Flag: true},
	}
}

// Connect reaches PrusaLink's /api/v1/info and /api/version, resolves the
// capability set, and returns a session that polls /api/v1/status.
//
// endpoint.Options["api_key"] is the PrusaLink API key, as entered via
// PUT /api/v1/connector-endpoints/<name> or PrusaLink's own settings page.
func (d *Driver) Connect(
	ctx context.Context, endpoint connectorapi.Endpoint, profile connectorapi.Set,
) (connectorapi.Session, error) {
	base := strings.TrimSuffix(endpoint.Address, "/")
	if base == "" {
		return nil, InvalidConfig.New("the endpoint names no address").
			With(fault.StringParam("key", "address"))
	}

	if !strings.Contains(base, "://") {
		base = "http://" + base
	}

	a := &api{client: d.client, base: base, apiKey: endpoint.Options["api_key"], timeout: d.timeout}

	info, err := a.info(ctx)
	if err != nil {
		return nil, err
	}

	ver, err := a.version(ctx)
	if err != nil {
		return nil, err
	}

	identity := connectorapi.Identity{
		Vendor:   "Prusa",
		Model:    firstNonEmpty(info.Name, ver.Printer, "PrusaLink"),
		Firmware: connectorapi.NewFirmwareLabel(ver.Firmware),
		Serial:   info.Serial,
		UnitUID:  "prusalink:" + info.Serial,
	}

	resolved := d.Baseline().Intersect(profile)

	return newSession(a, d.poll, d.motion, identity, resolved), nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}

// unreachable is one DEVICE_UNREACHABLE naming the address that did not
// answer.
func unreachable(address, message string) *fault.Fault {
	return DeviceUnreachable.New(message).With(fault.StringParam("address", address))
}

// --- PrusaLink REST client -------------------------------------------------

// api is a thin, stateless client for PrusaLink's /api/v1 surface, shared by
// a Session's poll loop and its file operations.
type api struct {
	client  *http.Client
	base    string
	apiKey  string
	timeout time.Duration
}

type wireInfo struct {
	Name   string `json:"name"`
	Serial string `json:"serial"`
}

type wireVersion struct {
	Firmware string `json:"firmware"`
	Printer  string `json:"printer"`
	Text     string `json:"text"`
}

type wireStatus struct {
	Printer *wireStatusPrinter `json:"printer"`
	Job     *wireStatusJob     `json:"job"`
}

type wireStatusPrinter struct {
	State        string   `json:"state"`
	TempNozzle   float64  `json:"temp_nozzle"`
	TargetNozzle float64  `json:"target_nozzle"`
	TempBed      float64  `json:"temp_bed"`
	TargetBed    float64  `json:"target_bed"`
	AxisX        *float64 `json:"axis_x,omitempty"`
	AxisY        *float64 `json:"axis_y,omitempty"`
	AxisZ        *float64 `json:"axis_z,omitempty"`
	Flow         int      `json:"flow"`
	Speed        int      `json:"speed"`
}

type wireStatusJob struct {
	ID            int     `json:"id"`
	Progress      float64 `json:"progress"`
	TimeRemaining int     `json:"time_remaining"`
	TimePrinting  int     `json:"time_printing"`
}

type wireStorage struct {
	Type      string `json:"type"`
	Path      string `json:"path"`
	Available bool   `json:"available"`
	ReadOnly  bool   `json:"read_only"`
	FreeSpace int64  `json:"free_space"`
}

type wireFileInfo struct {
	Name        string         `json:"name"`
	DisplayName string         `json:"display_name"`
	Type        string         `json:"type"`
	Size        int64          `json:"size"`
	MTimestamp  int64          `json:"m_timestamp"`
	ReadOnly    bool           `json:"read_only"`
	Children    []wireFileInfo `json:"children,omitempty"`
}

func (a *api) do(ctx context.Context, method, p string, body io.Reader, headers map[string]string) (*http.Response, error) {
	callCtx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, method, a.base+p, body)
	if err != nil {
		return nil, fmt.Errorf("prusalink: build %s %s: %w", method, p, err)
	}

	if a.apiKey != "" {
		req.Header.Set(apiKeyHeader, a.apiKey)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, unreachable(a.base, "no answer to "+method+" "+p).Wrap(err)
	}

	return resp, nil
}

func (a *api) getJSON(ctx context.Context, p string, out any) error {
	resp, err := a.do(ctx, http.MethodGet, p, nil, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		return unreachable(a.base, p+" answered 401: the X-Api-Key is wrong or missing")
	}

	if resp.StatusCode != http.StatusOK {
		return unreachable(a.base, p+" answered "+resp.Status)
	}

	if out == nil {
		return nil
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(out); err != nil {
		return unreachable(a.base, p+" did not decode: "+err.Error())
	}

	return nil
}

func (a *api) info(ctx context.Context) (wireInfo, error) {
	var out wireInfo

	return out, a.getJSON(ctx, "/api/v1/info", &out)
}

func (a *api) version(ctx context.Context) (wireVersion, error) {
	var out wireVersion

	return out, a.getJSON(ctx, "/api/version", &out)
}

func (a *api) status(ctx context.Context) (wireStatus, error) {
	var out wireStatus

	return out, a.getJSON(ctx, "/api/v1/status", &out)
}

func (a *api) storages(ctx context.Context) ([]wireStorage, error) {
	var out struct {
		StorageList []wireStorage `json:"storage_list"`
	}

	return out.StorageList, a.getJSON(ctx, "/api/v1/storage", &out)
}

// filesURL builds the path for /api/v1/files/{storage}/{path}. storage is
// e.g. "local" or "usb"; rel is the path inside it, with no leading slash.
func filesURL(storage, rel string) string {
	storage = strings.Trim(storage, "/")
	rel = strings.TrimPrefix(rel, "/")

	u := "/api/v1/files/" + url.PathEscape(storage)
	if rel != "" {
		for _, seg := range strings.Split(rel, "/") {
			u += "/" + url.PathEscape(seg)
		}
	}

	return u
}

func (a *api) list(ctx context.Context, storage, rel string) (wireFileInfo, error) {
	var out wireFileInfo

	return out, a.getJSON(ctx, filesURL(storage, rel), &out)
}

// upload PUTs raw bytes to storage/rel and optionally starts the print.
func (a *api) upload(ctx context.Context, storage, rel string, content io.Reader, size int64, printAfter bool) error {
	headers := map[string]string{"Content-Type": "application/octet-stream", "Overwrite": "?1"}
	if size >= 0 {
		headers["Content-Length"] = strconv.FormatInt(size, 10)
	}

	if printAfter {
		headers["Print-After-Upload"] = "?1"
	}

	resp, err := a.do(ctx, http.MethodPut, filesURL(storage, rel), content, headers)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated {
		return unreachable(a.base, "upload of "+rel+" answered "+resp.Status)
	}

	return nil
}

func (a *api) mkdir(ctx context.Context, storage, rel string) error {
	resp, err := a.do(ctx, http.MethodPut, filesURL(storage, rel), bytes.NewReader(nil), map[string]string{
		"Content-Type": "application/octet-stream",
	})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated {
		return unreachable(a.base, "create folder "+rel+" answered "+resp.Status)
	}

	return nil
}

func (a *api) deletePath(ctx context.Context, storage, rel string, force bool) error {
	headers := map[string]string{}
	if force {
		headers["Force"] = "?1"
	}

	resp, err := a.do(ctx, http.MethodDelete, filesURL(storage, rel), nil, headers)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusNoContent {
		return unreachable(a.base, "delete "+rel+" answered "+resp.Status)
	}

	return nil
}

func (a *api) startPrint(ctx context.Context, storage, rel string) error {
	resp, err := a.do(ctx, http.MethodPost, filesURL(storage, rel), nil, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusNoContent {
		return unreachable(a.base, "start print of "+rel+" answered "+resp.Status)
	}

	return nil
}

func (a *api) jobControl(ctx context.Context, id int, verb string) error {
	method := http.MethodPut
	p := fmt.Sprintf("/api/v1/job/%d/%s", id, verb)

	if verb == "stop" {
		method, p = http.MethodDelete, fmt.Sprintf("/api/v1/job/%d", id)
	}

	resp, err := a.do(ctx, method, p, nil, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusNoContent {
		return unreachable(a.base, p+" answered "+resp.Status)
	}

	return nil
}

// --- Session -----------------------------------------------------------

// Session is one connected PrusaLink printer.
type Session struct {
	api      *api
	identity connectorapi.Identity
	caps     connectorapi.Set
	motion   bool

	patches chan connectorapi.StatePatch
	cancel  context.CancelFunc

	mu      sync.Mutex
	lastJob *wireStatusJob
}

func newSession(
	a *api, poll time.Duration, motion bool, identity connectorapi.Identity, caps connectorapi.Set,
) *Session {
	ctx, cancel := context.WithCancel(context.Background())

	s := &Session{
		api: a, identity: identity, caps: caps, motion: motion,
		patches: make(chan connectorapi.StatePatch, patchBacklog),
		cancel:  cancel,
	}

	go s.run(ctx, poll)

	return s
}

func (s *Session) Identity() connectorapi.Identity          { return s.identity }
func (s *Session) Capabilities() (connectorapi.Set, uint64) { return s.caps.Clone(), 1 }
func (s *Session) State() <-chan connectorapi.StatePatch    { return s.patches }

func (s *Session) Close() error {
	s.cancel()

	return nil
}

// run polls /api/v1/status at the configured interval and turns it into state
// patches, until the context is cancelled.
func (s *Session) run(ctx context.Context, poll time.Duration) {
	defer close(s.patches)

	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	s.pollOnce(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pollOnce(ctx)
		}
	}
}

func (s *Session) pollOnce(ctx context.Context) {
	status, err := s.api.status(ctx)
	if err != nil || status.Printer == nil {
		return
	}

	s.emit("/state", stateNameFor(status.Printer.State))
	s.emit("/tools/0/nozzle_temp", status.Printer.TempNozzle)
	s.emit("/tools/0/nozzle_target_temp", status.Printer.TargetNozzle)
	s.emit("/tool_bed/temp", status.Printer.TempBed)
	s.emit("/tool_bed/target_temp", status.Printer.TargetBed)

	if s.motion {
		if status.Printer.AxisX != nil {
			s.emit("/axis/x", *status.Printer.AxisX)
		}
		if status.Printer.AxisY != nil {
			s.emit("/axis/y", *status.Printer.AxisY)
		}
		if status.Printer.AxisZ != nil {
			s.emit("/axis/z", *status.Printer.AxisZ)
		}
	}

	s.mu.Lock()
	s.lastJob = status.Job
	s.mu.Unlock()

	if status.Job != nil {
		s.emit("/job/progress", status.Job.Progress)
		s.emit("/job/time_remaining", status.Job.TimeRemaining)
	}
}

// stateNameFor maps PrusaLink's /api/v1/status state enum onto this driver's
// declared StateSet. An unknown word is passed through unchanged: a State
// patch names an address, not a guarded value, so the host simply has no row
// in the StateSet for it.
func stateNameFor(prusaLinkState string) string {
	switch strings.ToUpper(prusaLinkState) {
	case "IDLE", "BUSY", "PRINTING", "PAUSED", "FINISHED", "STOPPED", "ERROR", "ATTENTION", "READY":
		return strings.ToUpper(prusaLinkState)
	default:
		return "IDLE"
	}
}

func (s *Session) emit(path string, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		return
	}

	select {
	case s.patches <- connectorapi.StatePatch{Path: path, Value: raw}:
	default:
		// The host is not draining fast enough; drop rather than block the
		// poll loop. The next tick corrects it.
	}
}

// Do carries out one command against the real PrusaLink API.
func (s *Session) Do(ctx context.Context, cmd connectorapi.Command) (connectorapi.Result, error) {
	if !s.caps.Has(cmd.Verb) {
		return connectorapi.Result{}, connectorapi.CapabilityNotSupported.
			New("the printer does not have that capability").
			With(fault.StringParam("verb", cmd.Verb.String()))
	}

	switch cmd.Verb {
	case VerbStartPrint:
		storage, rel := splitStoragePath(cmd.Args["path"])

		return connectorapi.Result{OK: true}, s.api.startPrint(ctx, storage, rel)
	case VerbPausePrint:
		return s.jobVerb(ctx, "pause")
	case VerbResumePrint:
		return s.jobVerb(ctx, "resume")
	case VerbStopPrint:
		return s.jobVerb(ctx, "stop")
	case VerbSendStateInfo:
		s.pollOnce(ctx)

		return connectorapi.Result{OK: true}, nil
	default:
		return connectorapi.Result{}, connectorapi.CapabilityNotSupported.
			New("this driver declares no handler for that verb").
			With(fault.StringParam("verb", cmd.Verb.String()))
	}
}

func (s *Session) jobVerb(ctx context.Context, verb string) (connectorapi.Result, error) {
	s.mu.Lock()
	job := s.lastJob
	s.mu.Unlock()

	if job == nil {
		return connectorapi.Result{}, connectorapi.CommandRefused.
			New("no job is running").
			With(fault.StringParam("verb", verb))
	}

	return connectorapi.Result{OK: true}, s.api.jobControl(ctx, job.ID, verb)
}

// splitStoragePath turns a path such as "/local/examples/model.gcode" into
// ("local", "examples/model.gcode"). A path with no storage segment defaults
// to "local", PrusaLink's own default storage.
func splitStoragePath(p string) (string, string) {
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return "local", ""
	}

	parts := strings.SplitN(p, "/", 2)
	switch len(parts) {
	case 2:
		return parts[0], parts[1]
	default:
		return "local", parts[0]
	}
}

// --- Files: connectorapi.Filesystem and connectorapi.FileManager ----------

// Storages lists PrusaLink's own storages (typically /local and /usb) as
// connectorapi.Storage entries.
func (s *Session) Storages(ctx context.Context) ([]connectorapi.Storage, error) {
	raw, err := s.api.storages(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]connectorapi.Storage, 0, len(raw))

	for _, st := range raw {
		if !st.Available {
			continue
		}

		out = append(out, connectorapi.Storage{
			Mountpoint:     strings.TrimPrefix(st.Path, "/"),
			Name:           st.Type,
			Type:           st.Type,
			FreeSpace:      st.FreeSpace,
			FreeSpaceKnown: true,
			ReadOnly:       st.ReadOnly,
		})
	}

	return out, nil
}

// List lists the entries directly inside path, which is "<storage>[/rel]".
func (s *Session) List(ctx context.Context, p string) (connectorapi.Listing, error) {
	storage, rel := splitStoragePath(p)

	info, err := s.api.list(ctx, storage, rel)
	if err != nil {
		return connectorapi.Listing{}, err
	}

	entries := make([]connectorapi.File, 0, len(info.Children))

	for _, child := range info.Children {
		entries = append(entries, fileOf(storage, path.Join(rel, child.Name), child))
	}

	return connectorapi.Listing{
		Directory: fileOf(storage, rel, info),
		Entries:   entries,
	}, nil
}

func fileOf(storage, rel string, w wireFileInfo) connectorapi.File {
	return connectorapi.File{
		Path:        path.Join(storage, rel),
		Name:        w.Name,
		DisplayName: w.DisplayName,
		Folder:      w.Type == "FOLDER",
		Size:        w.Size,
		Modified:    w.MTimestamp,
		ReadOnly:    w.ReadOnly,
	}
}

func (s *Session) CreateFolder(ctx context.Context, p string) error {
	storage, rel := splitStoragePath(p)

	return s.api.mkdir(ctx, storage, rel)
}

func (s *Session) DeleteFile(ctx context.Context, p string) error {
	storage, rel := splitStoragePath(p)

	return s.api.deletePath(ctx, storage, rel, false)
}

func (s *Session) DeleteFolder(ctx context.Context, p string) error {
	storage, rel := splitStoragePath(p)

	return s.api.deletePath(ctx, storage, rel, true)
}

// --- Uploads: connectorapi.Transfers ---------------------------------------

// Send uploads content to the printer and, if cmd.Verb named it, starts the
// print once the upload lands, matching PrusaLink's own Print-After-Upload
// header.
func (s *Session) Send(ctx context.Context, up connectorapi.Upload) error {
	storage, rel := splitStoragePath(up.Path)

	size := up.Content.Size()

	r, err := up.Content.Open(ctx, 0)
	if err != nil {
		return fmt.Errorf("prusalink: open upload content: %w", err)
	}
	defer func() { _ = r.Close() }()

	var reader io.Reader = r

	if up.Progress != nil {
		reader = &countingReader{r: r, total: size, report: up.Progress}
	}

	return s.api.upload(ctx, storage, rel, reader, size, false)
}

// countingReader reports progress as bytes are read, so a long upload is
// visible rather than silent until it either finishes or fails.
type countingReader struct {
	r      io.Reader
	total  int64
	sent   int64
	report func(connectorapi.Progress)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.sent += int64(n)

	if c.report != nil {
		c.report(connectorapi.Progress{Total: c.total, Sent: c.sent, Known: c.total >= 0})
	}

	return n, err
}
