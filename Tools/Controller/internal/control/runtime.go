package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pccontroller.local/controller/internal/appconfig"
	"pccontroller.local/controller/internal/link"
	"pccontroller.local/controller/internal/native"
	"pccontroller.local/controller/internal/portowner"
	"pccontroller.local/controller/internal/ports"
	"pccontroller.local/controller/internal/productidentity"
)

type Options struct {
	Filter                ports.Filter
	BaudRate              int
	StartupWait           time.Duration
	RequestTimeout        time.Duration
	HelloAttempts         int
	ResetOnReconnect      bool
	ReconnectInitialDelay time.Duration
	ReconnectMaximumDelay time.Duration
	VirtualSeatTravel     time.Duration
}

type Snapshot struct {
	Connected              bool
	Paused                 bool
	Port                   ports.Info
	Hello                  native.Hello
	BoardName              native.BoardName
	HaveBoardName          bool
	Status                 native.Status
	Settings               native.Settings
	HaveStatus             bool
	HaveSettings           bool
	StatusUpdated          time.Time
	ConnectionState        string
	ConnectionReason       string
	ConnectionUpdated      time.Time
	ConnectionPhase        string
	ConnectionAttempt      uint64
	ConnectionGeneration   uint64
	ConnectionAttemptStart time.Time
	ConnectionNextRetry    time.Time
	ConnectionRetryDelay   time.Duration
	ConnectionCandidate    ports.Info
	FrontPanel             native.FrontPanel
	HaveFrontPanel         bool
	HaveFrontPanelSegments bool
	FrontPanelUpdated      time.Time
	StatusLED              native.StatusLEDState
	HaveStatusLED          bool
	StatusLEDUpdated       time.Time
	// StatusLEDEpoch is assigned by remote consumers. The primary runtime keeps
	// it zero and exposes StatusLEDRevision as the monotonic order within this
	// host process.
	StatusLEDEpoch    uint64
	StatusLEDRevision uint64
	PWMValues         *native.PWMValues
	PWMRevision       uint64
	PWMUpdated        time.Time
	PWMRecall         [16]PWMRecallValue
	Motion            MotionSnapshot
	ProgramState      ProgramStateSnapshot
	Programming       ProgrammingSnapshot
	RFLearning        RFLearnState
	Macros            MacroSnapshot
	Effects           []EffectDescriptor
	EffectGroups      []EffectGroupDescriptor
	EmergencyStop     EmergencyStopState      `json:"emergency_stop"`
	HardwareProblems  []ports.HardwareProblem `json:"hardware_problems,omitempty"`
	PortProcess       PortProcessSnapshot     `json:"port_process"`
}

// MotionSideState separates a user's semantic seat request from the exact
// relay mask currently applied by the board. During a safe direction reversal
// the enable relay must briefly drop; Transitioning keeps presentation clients
// on the requested direction without hiding the raw relay edge stream.
type MotionSideState struct {
	Requested     string    `json:"requested"`
	Applied       string    `json:"applied"`
	Transitioning bool      `json:"transitioning"`
	Revision      uint64    `json:"revision"`
	UpdatedAt     time.Time `json:"updated_at,omitempty"`
}

// MotionSnapshot is the coordinator-owned semantic state for both interlocked
// motion sides. Raw electrical truth remains available in Status.ActiveRelays.
type MotionSnapshot struct {
	Left       MotionSideState           `json:"left"`
	Right      MotionSideState           `json:"right"`
	Simulation *MotionSimulationSnapshot `json:"simulation,omitempty"`
}

type PortProcessSnapshot struct {
	Supported        bool             `json:"supported"`
	State            string           `json:"state"`
	Port             string           `json:"port,omitempty"`
	PID              uint32           `json:"pid,omitempty"`
	Name             string           `json:"name,omitempty"`
	Executable       string           `json:"executable,omitempty"`
	ProcessStartTime uint64           `json:"process_start_time_100ns,omitempty"`
	Window           portowner.Window `json:"window,omitempty"`
	ObservedAt       time.Time        `json:"observed_at"`
	TakeoverReady    bool             `json:"takeover_ready"`
	Error            string           `json:"error,omitempty"`
}

type Event struct {
	ID          uint64
	Time        time.Time
	Kind        string
	Stream      string
	Text        string
	Frame       native.Frame
	Lifecycle   string
	Port        ports.Info
	Reason      string
	State       string
	Gesture     string
	Source      string
	Target      string
	Targets     []string
	MessageType string
	Action      string
	Severity    string
	Correlation string
	Delivery    string
	Metadata    map[string]string
	Programming *ProgrammingSnapshot
	RFCode      uint32
	RFBits      byte
	RFProtocol  byte
	RFPulseUS   uint16
	RFID        byte
	HaveRFID    bool
	ResetCause  byte
	ResetCount  uint32

	// Catalog-only authoring events must never be treated as automation input.
	SuppressAutomation bool
}

// Message is the living, transport-neutral notification request. Targets are
// capability selectors advertised by receivers; board, lcd, and all have
// host-owned delivery semantics in addition to the normal event stream.
type Message struct {
	Source      string
	Targets     []string
	MessageType string
	Text        string
	Line1       string
	Line2       string
	Action      string
	Severity    string
	Correlation string
	Delivery    string
	Metadata    map[string]string
}

// CommandEvidence is emitted only after the board acknowledges a command. Its
// MCU timestamp lets recorders preserve activation deltas without trusting
// host USB/network arrival time.
type CommandEvidence struct {
	RelayEdge    bool          `json:"relay_edge,omitempty"`
	RelayMask    byte          `json:"relay_mask,omitempty"`
	Opcode       byte          `json:"opcode"`
	Payload      []byte        `json:"payload,omitempty"`
	DeviceMicros uint32        `json:"device_micros"`
	Timed        bool          `json:"timed"`
	ObservedAt   time.Time     `json:"observed_at"`
	Source       CommandSource `json:"source,omitempty"`
}

type rfGestureKey struct {
	code     uint32
	bits     byte
	protocol byte
}

const (
	rfHoldAfter        = 600 * time.Millisecond
	rfReleaseAfter     = link.RFContinuityGap
	rfDoubleClickAfter = 400 * time.Millisecond
)

type rfGestureState struct {
	firstSeen         time.Time
	lastSeen          time.Time
	lastRepeat        time.Time
	held              bool
	double            bool
	timer             *time.Timer
	event             native.DeviceEvent
	firstDeviceMicros uint32
	deviceTimed       bool
	wireSession       *link.Session
}

type rfClickState struct {
	releasedAt  time.Time
	timer       *time.Timer
	event       native.DeviceEvent
	wireSession *link.Session
}

type connectionEventSignature struct {
	Lifecycle  string
	State      string
	Reason     string
	Port       string
	VID        string
	PID        string
	Serial     string
	InstanceID string
}

type Runtime struct {
	stripConfigMu        sync.RWMutex
	stripConfig          func() appconfig.UI
	stripFrameConfig     appconfig.UI
	stripFrameActive     bool
	stripFrameGeneration uint64

	pwmActionOnce   sync.Once
	pwmActionGate   chan struct{}
	pwmCancelMu     sync.Mutex
	pwmActionCancel context.CancelFunc
	pwmActionEpoch  atomic.Uint64
	automationAppMu sync.RWMutex
	automationApp   func(context.Context, appconfig.AutomationAction) error
	options         Options
	mediaPlayback   mediaPlaybackState

	openMu                 sync.Mutex
	closeMu                sync.Mutex
	detachMu               sync.Mutex
	segmentCommandMu       sync.Mutex
	segmentRevision        atomic.Uint64
	mu                     sync.RWMutex
	closeEpoch             uint64
	closeInProgress        bool
	session                *link.Session
	retainedClose          []link.OpenResult
	port                   ports.Info
	hello                  native.Hello
	status                 native.Status
	settings               native.Settings
	boardName              native.BoardName
	haveStatus             bool
	haveSettings           bool
	haveBoardName          bool
	frontPanel             native.FrontPanel
	haveFrontPanel         bool
	haveFrontPanelSegments bool
	frontPanelUpdated      time.Time
	statusLED              native.StatusLEDState
	haveStatusLED          bool
	statusLEDUpdated       time.Time
	statusLEDRevision      uint64
	statusLEDPublished     native.StatusLEDState
	haveStatusLEDPublished bool
	statusLEDPublishedAt   time.Time
	statusLEDFlush         *time.Timer
	pwmValues              native.PWMValues
	havePWMValues          bool
	pwmRevision            uint64
	pwmUpdated             time.Time
	pwmRecall              [16]PWMRecallValue
	pwmRecallGeneration    uint64
	pwmRecallOptionsMu     sync.RWMutex
	pwmRecallOptions       func() CommandOptions
	motion                 MotionSnapshot
	virtualSeats           virtualSeatPositions
	virtualSeatTimer       *time.Timer
	motionRevision         uint64
	motionIntentToken      [2]uint64
	motionIntentPending    [2]bool
	motionIntentDeadline   [2]time.Time
	motionHolds            [2]MotionHoldLease
	motionHoldRevoked      map[string]time.Time
	statusUpdated          time.Time
	paused                 bool
	connecting             bool
	connectCancel          context.CancelFunc
	connectDone            chan struct{}
	autoOpen               func(context.Context, link.DiscoveryOptions) (link.OpenResult, error)
	openAuthenticated      func(context.Context, ports.Info, link.DiscoveryOptions) (link.OpenResult, error)
	generation             uint64
	connectionState        string
	connectionReason       string
	connectionUpdated      time.Time
	connectionAttempt      uint64
	connectionAttemptStart time.Time
	connectionNextRetry    time.Time
	connectionRetryDelay   time.Duration
	connectionCandidate    ports.Info
	resetLinesMu           sync.Mutex
	resetLinesChecked      time.Time
	resetLinesAvailable    bool
	resetLinesPort         ports.Info
	resetLinesReason       string
	reconnectEpoch         uint64
	resetIssued            bool
	portRebindAllowed      bool
	hardwareProblems       []ports.HardwareProblem
	hardwareProblemScan    func(ports.Filter) ([]ports.HardwareProblem, error)
	hardwareProblemEpoch   uint64
	transportActivityMu    sync.Mutex
	transportLossActive    atomic.Bool
	transportClosing       atomic.Bool
	activeUseMask          atomic.Uint32
	outputScheduler        *OutputScheduler
	deviceObserver         func(ports.Info, native.Hello)
	connectionReadyHandler func(ports.Info, native.Hello)
	beforeDisconnect       func(string)
	afterCloseOpenUnlock   func()
	beforeConnectAdmission func()

	events chan Event

	eventMu       sync.Mutex
	eventLog      []Event
	activityLog   []Event
	rfActivityLog []Event
	rfLastSeen    map[rfGestureKey]time.Time
	rfReceptions  map[rfGestureKey]RFReception
	rfReplaceMu   sync.Mutex
	rfLearnOpsMu  sync.Mutex
	nextEventID   uint64
	eventNotify   chan struct{}
	rfMu          sync.Mutex
	rfClockProbe  atomic.Bool
	rfGestures    map[rfGestureKey]*rfGestureState
	rfClicks      map[rfGestureKey]*rfClickState

	rfLearnMu    sync.RWMutex
	rfLearnState RFLearnState

	historyConfigureMu         sync.Mutex
	historyMu                  sync.RWMutex
	historyRetention           time.Duration
	historySampleEvery         time.Duration
	historyLastSample          time.Time
	statusHistory              []StatusSample
	timeline                   []TimelineEntry
	timelineLimit              int
	timelinePath               string
	historyWriteOnce           sync.Once
	historyWrites              chan TimelineEntry
	statusHistoryPath          string
	statusHistoryWriteOnce     sync.Once
	statusHistoryWrites        chan measurementWrite
	lcdPresenter               *LCDPresenter
	programState               *ProgramStateManager
	programStateSyncMu         sync.Mutex
	programmingMu              sync.Mutex
	programming                ProgrammingSnapshot
	programStateSent           bool
	programStateSentGeneration uint64
	programStateSentRevision   uint64
	programStateSentMode       ProgramMode
	macroRunner                *MacroRunner
	mediaTimeline              mediaTimelineState
	emergencyStop              atomic.Bool
	emergencyStopOperationMu   sync.Mutex
	emergencyStopStateMu       sync.RWMutex
	emergencyStopState         EmergencyStopState
	displayMu                  sync.Mutex
	lcdMessageCancel           context.CancelFunc

	commandObserverMu      sync.RWMutex
	commandObservers       map[uint64]func(CommandEvidence)
	nextCommandObserver    uint64
	pwmTrace               pwmWriteTraceState
	hostMenuRequestMu      sync.RWMutex
	hostMenuRequestHandler func(native.HostMenuContentRequest)
	portProcess            PortProcessSnapshot
	portMonitorStarted     bool
	connectionEventMu      sync.Mutex
	connectionEvents       map[string]connectionEventSignature
}

var (
	openResetSession = link.OpenContext
	listResetPorts   = ports.List
)

const (
	programStateHeartbeatPeriod  = 2 * time.Second
	boardLivenessProbePeriod     = 5 * time.Second
	boardLivenessFailureLimit    = 3
	defaultReconnectInitialDelay = 500 * time.Millisecond
	defaultReconnectMaximumDelay = 15 * time.Second
)

const (
	activeUseProgram uint32 = 1 << iota
	activeUseMacroPlayback
	activeUseMacroRecording
	activeUseMelody
	activeUseStatusEffect
	activeUseStrip
)

func New(options Options) *Runtime {
	options = normalizedOptions(options)
	runtime := &Runtime{
		options: options, events: make(chan Event, 512),
		autoOpen:            link.AutoOpen,
		openAuthenticated:   link.OpenAuthenticated,
		hardwareProblemScan: ports.ListHardwareProblems,
		eventNotify:         make(chan struct{}),
		connectionEvents:    make(map[string]connectionEventSignature),
		connectionState:     "disconnected",
		connectionUpdated:   time.Now(),
		historyRetention:    24 * time.Hour,
		historySampleEvery:  time.Second,
		timelineLimit:       2000,
		emergencyStopState: EmergencyStopState{
			ChangedAt: time.Now(),
		},
	}
	runtime.programState = NewProgramStateManager(func(state ProgramStateSnapshot) {
		runtime.setActiveUseState(activeUseProgram, state.Mode == ProgramRunning)
		runtime.publishEvent(Event{
			Kind: "program.state", Lifecycle: "changed",
			State: string(state.Mode), Reason: state.Reason,
			Text: fmt.Sprintf("program state %s: %s", state.Mode, state.Reason),
		})
		go runtime.syncProgramState(state, "changed")
	})
	runtime.lcdPresenter = NewLCDPresenter(runtime)
	runtime.startPortProcessMonitor()
	return runtime
}

func (runtime *Runtime) startPortProcessMonitor() {
	runtime.mu.Lock()
	if runtime.portMonitorStarted {
		runtime.mu.Unlock()
		return
	}
	runtime.portMonitorStarted = true
	runtime.mu.Unlock()
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			runtime.refreshPortProcess()
		}
	}()
}

func (runtime *Runtime) refreshPortProcess() {
	runtime.refreshPortProcessWith(portowner.FindOwner)
}

func (runtime *Runtime) refreshPortProcessWith(findOwner func(context.Context, string) (portowner.Owner, bool, error)) {
	runtime.mu.RLock()
	port, previous := runtime.port.Name, runtime.portProcess
	paused, session := runtime.paused, runtime.session
	runtime.mu.RUnlock()
	connected := session != nil
	if port == "" {
		return
	}
	var owner portowner.Owner
	var found bool
	var err error
	if connected {
		// An open exclusive serial session is direct ownership evidence. Do not
		// turn a privileged OS enumeration failure into "unknown" for our own port.
		executable, _ := os.Executable()
		owner = portowner.Owner{PID: uint32(os.Getpid()), Name: filepath.Base(executable), Executable: executable}
		found = true
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
		owner, found, err = findOwner(ctx, port)
		cancel()
	}
	next := PortProcessSnapshot{Supported: true, State: "free", Port: port, ObservedAt: time.Now(), TakeoverReady: !connected && !paused}
	if err != nil {
		next.State, next.Error = "unknown", err.Error()
	}
	if found {
		next.State = "owned"
		next.PID, next.Name, next.Executable, next.ProcessStartTime, next.Window = owner.PID, owner.Name, owner.Executable, owner.ProcessStartTime, owner.Window
	}
	runtime.mu.Lock()
	// A slow OS lookup must not overwrite a connection opened/closed meanwhile.
	if runtime.port.Name != port || runtime.session != session || runtime.paused != paused {
		runtime.mu.Unlock()
		return
	}
	runtime.portProcess = next
	runtime.mu.Unlock()
	if previous.State == next.State && previous.PID == next.PID && previous.Port == next.Port && previous.Error == next.Error {
		return
	}
	metadata := map[string]string{"port": port, "state": next.State}
	if next.PID != 0 {
		metadata["pid"] = strconv.FormatUint(uint64(next.PID), 10)
		metadata["process"] = next.Name
		metadata["executable"] = next.Executable
	}
	runtime.publishEvent(Event{Kind: "port.process.changed", Lifecycle: "changed", Port: runtime.Snapshot().Port, State: next.State, Reason: next.Error, Metadata: metadata, Text: fmt.Sprintf("port %s process state: %s", port, next.State)})
	if previous.State == "owned" && next.State == "free" && next.TakeoverReady {
		runtime.publishEvent(Event{Kind: "port.takeover.ready", Lifecycle: "ready", Port: runtime.Snapshot().Port, State: "free", Text: fmt.Sprintf("port %s is free; authenticated takeover will be attempted", port)})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := runtime.Connect(ctx); err != nil {
				runtime.PublishHostEvent("port.takeover.failed", fmt.Sprintf("port %s takeover failed: %v", port, err))
			} else {
				runtime.PublishHostEvent("port.takeover.connected", fmt.Sprintf("port %s takeover connected", port))
			}
		}()
	}
}

func (runtime *Runtime) LCDPresenter() *LCDPresenter {
	return runtime.lcdPresenter
}

func (runtime *Runtime) ProgramState() ProgramStateSnapshot {
	return runtime.programState.Snapshot()
}

// MacroRunner returns the single runner registered by the command engine so
// interactive views observe the same library, recorder, and playback state.
func (runtime *Runtime) MacroRunner() *MacroRunner {
	runtime.mu.RLock()
	defer runtime.mu.RUnlock()
	return runtime.macroRunner
}

func (runtime *Runtime) setMacroRunner(runner *MacroRunner) {
	runtime.mu.Lock()
	runtime.macroRunner = runner
	runtime.mu.Unlock()
}

func (runtime *Runtime) bindOutputScheduler(scheduler *OutputScheduler) *OutputScheduler {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.outputScheduler == nil {
		if scheduler == nil {
			scheduler = NewOutputScheduler(runtime)
		}
		runtime.outputScheduler = scheduler
	}
	return runtime.outputScheduler
}

// EnsureOutputScheduler returns the one scheduler shared by command, library,
// IPC, and UI facades. A second unregistered scheduler would make its live
// streams invisible to transport-loss diagnostics.
func (runtime *Runtime) EnsureOutputScheduler() *OutputScheduler {
	return runtime.bindOutputScheduler(nil)
}

func (runtime *Runtime) SetProgramState(owner string, mode ProgramMode, reason string) (ProgramStateSnapshot, error) {
	if mode == ProgramRunning && runtime.emergencyStop.Load() {
		return runtime.ProgramState(), ErrEmergencyStopActive
	}
	return runtime.programState.Set(owner, mode, reason)
}

func (runtime *Runtime) AcquireProgramState(owner, reason string) (*ProgramStateLease, ProgramStateSnapshot, error) {
	if runtime.emergencyStop.Load() {
		return nil, runtime.ProgramState(), ErrEmergencyStopActive
	}
	return runtime.programState.Acquire(owner, reason)
}

func normalizedOptions(options Options) Options {
	if options.BaudRate == 0 {
		options.BaudRate = link.DefaultBaudRate
	}
	if options.StartupWait == 0 {
		options.StartupWait = 1200 * time.Millisecond
	}
	if options.RequestTimeout == 0 {
		options.RequestTimeout = 1200 * time.Millisecond
	}
	if options.HelloAttempts == 0 {
		options.HelloAttempts = 3
	}
	if options.ReconnectInitialDelay <= 0 {
		options.ReconnectInitialDelay = defaultReconnectInitialDelay
	}
	if options.ReconnectMaximumDelay <= 0 {
		options.ReconnectMaximumDelay = defaultReconnectMaximumDelay
	}
	if options.ReconnectMaximumDelay < options.ReconnectInitialDelay {
		options.ReconnectMaximumDelay = options.ReconnectInitialDelay
	}
	if options.VirtualSeatTravel < 100*time.Millisecond || options.VirtualSeatTravel > time.Minute {
		options.VirtualSeatTravel = 3 * time.Second
	}
	return options
}

func (runtime *Runtime) Events() <-chan Event {
	return runtime.events
}

// ObserveCommands registers a lightweight command recorder. Callbacks run in
// acknowledgement order; the returned release function is idempotent.
func (runtime *Runtime) ObserveCommands(observer func(CommandEvidence)) func() {
	if observer == nil {
		return func() {}
	}
	runtime.commandObserverMu.Lock()
	if runtime.commandObservers == nil {
		runtime.commandObservers = make(map[uint64]func(CommandEvidence))
	}
	runtime.nextCommandObserver++
	id := runtime.nextCommandObserver
	runtime.commandObservers[id] = observer
	runtime.commandObserverMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			runtime.commandObserverMu.Lock()
			delete(runtime.commandObservers, id)
			runtime.commandObserverMu.Unlock()
		})
	}
}

func (runtime *Runtime) PublishHostEvent(kind, text string) {
	runtime.publish(kind, text, native.Frame{})
}

func (runtime *Runtime) PublishStructuredEvent(event Event) Event {
	return runtime.publishEvent(event)
}

// SetHostMenuRequestHandler installs the optional host-menu content responder. It
// receives only validated unsolicited schema-1 requests and never runs on the
// serial pump goroutine.
func (runtime *Runtime) SetHostMenuRequestHandler(handler func(native.HostMenuContentRequest)) {
	runtime.hostMenuRequestMu.Lock()
	runtime.hostMenuRequestHandler = handler
	runtime.hostMenuRequestMu.Unlock()
}

func (runtime *Runtime) dispatchHostMenuRequest(request native.HostMenuContentRequest) {
	runtime.hostMenuRequestMu.RLock()
	handler := runtime.hostMenuRequestHandler
	runtime.hostMenuRequestMu.RUnlock()
	if handler != nil {
		go handler(request)
	}
}

func (runtime *Runtime) LatestEventID() uint64 {
	runtime.eventMu.Lock()
	defer runtime.eventMu.Unlock()
	return runtime.nextEventID
}

func (runtime *Runtime) WaitEvent(
	ctx context.Context,
	afterID uint64,
	kind string,
) (Event, error) {
	return runtime.WaitEventFilter(ctx, afterID, kind, nil)
}

// WaitEventFilter supports the versionless opcode explorer path without
// teaching the host about each experimental opcode. A nil opcode accepts any
// frame; an exact opcode also matches currently unknown unsolicited frames.
func (runtime *Runtime) WaitEventFilter(
	ctx context.Context,
	afterID uint64,
	kind string,
	opcode *byte,
) (Event, error) {
	return runtime.WaitEventStreamFilter(ctx, afterID, kind, opcode, "")
}

// WaitEventStreamFilter selects an independent semantic stream. The activity
// ring is retained separately so animation frames and measurements cannot
// evict useful one-shot events before a UI or bridge consumer receives them.
func (runtime *Runtime) WaitEventStreamFilter(
	ctx context.Context,
	afterID uint64,
	kind string,
	opcode *byte,
	stream string,
) (Event, error) {
	stream = strings.ToLower(strings.TrimSpace(stream))
	if stream != "" && stream != EventStreamActivity && stream != EventStreamState &&
		stream != EventStreamTelemetry && stream != EventStreamDebug {
		return Event{}, fmt.Errorf("unknown event stream %q", stream)
	}
	for {
		runtime.eventMu.Lock()
		events := runtime.eventLog
		if stream == EventStreamActivity {
			events = runtime.activityLog
		}
		for _, event := range events {
			if event.ID > afterID &&
				(kind == "" || eventKindMatches(kind, event.Kind)) &&
				(stream == "" || event.Stream == stream) &&
				(opcode == nil || event.Frame.Opcode == *opcode) {
				runtime.eventMu.Unlock()
				return event, nil
			}
		}
		notify := runtime.eventNotify
		runtime.eventMu.Unlock()
		select {
		case <-ctx.Done():
			return Event{}, ctx.Err()
		case <-notify:
		}
	}
}

const (
	EventStreamActivity  = "activity"
	EventStreamState     = "state"
	EventStreamTelemetry = "telemetry"
	EventStreamDebug     = "debug"
)

// EventStreamForKind is the canonical cross-UI classification. Continuous
// streams still update live state immediately, but stay out of human activity
// feeds unless a caller explicitly subscribes to state/telemetry/debug.
func EventStreamForKind(kind string) string {
	kind = strings.ToLower(strings.TrimSpace(kind))
	switch kind {
	case "telemetry":
		return EventStreamTelemetry
	case "rx", "tx", "opcode", "pwm.write.ack":
		return EventStreamDebug
	case "front_panel.changed", "front_panel.segment", "status_led.changed", "pwm.changed", "buzzer.note", "illumination.changed", "settings.changed", "peripherals.changed", "motion.changed", "melodies.changed":
		return EventStreamState
	}
	if strings.HasPrefix(kind, "measurement.") || strings.HasSuffix(kind, ".measurement") ||
		strings.HasSuffix(kind, ".sample") {
		return EventStreamTelemetry
	}
	if strings.HasSuffix(kind, ".frame") {
		return EventStreamState
	}
	return EventStreamActivity
}

// Settings reads the authoritative live EEPROM settings and updates the shared
// runtime snapshot through the ordinary response observer.
func (runtime *Runtime) Settings(ctx context.Context) (native.Settings, error) {
	frame, err := runtime.Request(ctx, native.OpGetSettings, nil, native.OpSettings)
	if err != nil {
		return native.Settings{}, err
	}
	return native.ParseSettings(frame.Payload)
}

// SetSettings applies a complete settings record, waits for durable readback,
// then publishes one shared state event so every client converges without
// polling. Callers must first read and preserve fields they do not own.
func (runtime *Runtime) SetSettings(
	ctx context.Context,
	settings native.Settings,
) (native.Settings, error) {
	payload, err := settings.Payload()
	if err != nil {
		return native.Settings{}, err
	}
	if err := runtime.Command(ctx, native.OpSetSettings, payload); err != nil {
		return native.Settings{}, err
	}
	wanted := settings
	wanted.Persisted = true
	deadline := time.Now().Add(1700 * time.Millisecond)
	for {
		confirmed, readErr := runtime.Settings(ctx)
		if readErr == nil && confirmed == wanted {
			runtime.PublishStructuredEvent(Event{
				Kind: "settings.changed", Stream: EventStreamState,
				Text: "board settings applied live and verified durable",
				Metadata: map[string]string{
					"light_mode":     strconv.Itoa(int(confirmed.LightMode)),
					"on_brightness":  strconv.Itoa(int(confirmed.OnBrightness)),
					"off_brightness": strconv.Itoa(int(confirmed.OffBrightness)),
					"persisted":      strconv.FormatBool(confirmed.Persisted),
				},
			})
			return confirmed, nil
		}
		if time.Now().After(deadline) {
			if readErr != nil {
				return native.Settings{}, fmt.Errorf("verify settings persistence: %w", readErr)
			}
			return native.Settings{}, errors.New("settings were applied but EEPROM persistence was not confirmed")
		}
		select {
		case <-ctx.Done():
			return native.Settings{}, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func IsActivityEvent(event Event) bool {
	stream := strings.ToLower(strings.TrimSpace(event.Stream))
	if stream == "" {
		stream = EventStreamForKind(event.Kind)
	}
	return stream == EventStreamActivity
}

func eventKindMatches(requested, actual string) bool {
	requested = strings.ToLower(strings.TrimSpace(requested))
	actual = strings.ToLower(strings.TrimSpace(actual))
	return requested == actual ||
		(requested != "" && strings.HasPrefix(actual, requested+"."))
}

func (runtime *Runtime) Snapshot() Snapshot { return runtime.snapshot(true) }

// BoardSnapshot returns cached live state without expanding effect catalogs.
// Internal observers must not copy the user library for every telemetry event.
func (runtime *Runtime) BoardSnapshot() Snapshot { return runtime.snapshot(false) }

func (runtime *Runtime) snapshot(includeCatalog bool) Snapshot {
	programState := runtime.ProgramState()
	rfLearning := runtime.RFLearnState()
	emergencyStop := runtime.EmergencyStop()
	runtime.mu.RLock()
	hardwareProblems := cloneHardwareProblems(runtime.hardwareProblems)
	snapshot := Snapshot{
		Connected:              runtime.sessionUsableLocked(),
		Paused:                 runtime.paused,
		Port:                   runtime.port,
		Hello:                  runtime.hello,
		BoardName:              runtime.boardName,
		HaveBoardName:          runtime.haveBoardName,
		Status:                 runtime.status,
		Settings:               runtime.settings,
		HaveStatus:             runtime.haveStatus,
		HaveSettings:           runtime.haveSettings,
		StatusUpdated:          runtime.statusUpdated,
		ConnectionState:        runtime.connectionState,
		ConnectionReason:       runtime.connectionReason,
		ConnectionUpdated:      runtime.connectionUpdated,
		ConnectionPhase:        runtime.connectionPhaseLocked(),
		ConnectionAttempt:      runtime.connectionAttempt,
		ConnectionGeneration:   runtime.generation,
		ConnectionAttemptStart: runtime.connectionAttemptStart,
		ConnectionNextRetry:    runtime.connectionNextRetry,
		ConnectionRetryDelay:   runtime.connectionRetryDelay,
		ConnectionCandidate:    runtime.connectionCandidate,
		FrontPanel:             runtime.frontPanel, HaveFrontPanel: runtime.haveFrontPanel,
		HaveFrontPanelSegments: runtime.haveFrontPanelSegments,
		FrontPanelUpdated:      runtime.frontPanelUpdated,
		StatusLED:              runtime.statusLED, HaveStatusLED: runtime.haveStatusLED,
		StatusLEDUpdated: runtime.statusLEDUpdated, StatusLEDRevision: runtime.statusLEDRevision,
		Motion:           runtime.motion,
		ProgramState:     programState,
		Programming:      runtime.programming,
		RFLearning:       rfLearning,
		EmergencyStop:    emergencyStop,
		HardwareProblems: hardwareProblems,
		PortProcess:      runtime.portProcess,
		PWMRevision:      runtime.pwmRevision, PWMUpdated: runtime.pwmUpdated,
	}
	if runtime.havePWMValues {
		values := runtime.pwmValues
		snapshot.PWMValues = &values
	}
	if snapshot.Connected && runtime.virtualSeats.valid {
		snapshot.Motion.Simulation = runtime.virtualSeats.snapshot(time.Now(), runtime.options.VirtualSeatTravel)
	}
	if runtime.session != nil && runtime.pwmRecallGeneration == runtime.generation {
		snapshot.PWMRecall = runtime.pwmRecall
	}
	runner := runtime.macroRunner
	runtime.mu.RUnlock()
	// Catalog expansion calls configuration/library providers and sorts/clones
	// user effects. Never hold the connection lock across that presentation work:
	// a waiting writer also blocks subsequent RWMutex readers, including the
	// prepared executor's small session-generation check.
	if includeCatalog && runner != nil {
		snapshot.Effects = runner.EffectCatalog()
		snapshot.EffectGroups = runner.EffectGroups()
	}
	return snapshot
}

// ResetLinesCapability returns the backend-selected physical reset target.
// It performs a throttled enumeration only when no connected, remembered, or
// discovery candidate exists, so presentation clients do not infer transport
// capabilities from strings and hot board snapshots remain polling-free.
func (runtime *Runtime) ResetLinesCapability() (bool, ports.Info, string) {
	runtime.refreshResetLinesCapability()
	runtime.mu.RLock()
	defer runtime.mu.RUnlock()
	return runtime.resetLinesAvailable, runtime.resetLinesPort, runtime.resetLinesReason
}

func (runtime *Runtime) refreshResetLinesCapability() {
	runtime.resetLinesMu.Lock()
	defer runtime.resetLinesMu.Unlock()
	now := time.Now()
	runtime.mu.RLock()
	connected := runtime.session != nil
	port := runtime.port
	candidate := runtime.connectionCandidate
	filter := runtime.options.Filter
	checked := runtime.resetLinesChecked
	runtime.mu.RUnlock()

	selected := candidate
	if connected || strings.TrimSpace(port.Name) != "" {
		selected = port
	}
	if name := strings.TrimSpace(selected.Name); name != "" {
		available := !link.IsNetworkEndpoint(name)
		reason := ""
		if !available {
			reason = link.ErrControlLinesUnsupported.Error()
		}
		runtime.mu.Lock()
		runtime.resetLinesChecked = now
		runtime.resetLinesAvailable = available
		runtime.resetLinesPort = selected
		runtime.resetLinesReason = reason
		runtime.mu.Unlock()
		return
	}
	if !checked.IsZero() && now.Sub(checked) < time.Second {
		return
	}

	all, err := listResetPorts()
	available := false
	reason := ""
	selected = ports.Info{}
	if err != nil {
		reason = fmt.Sprintf("enumerate serial devices for DTR reset: %v", err)
	} else {
		candidates := ports.Candidates(all, filter)
		switch len(candidates) {
		case 0:
			reason = "no serial port matches the configured filters"
		case 1:
			selected = candidates[0]
			available = !link.IsNetworkEndpoint(selected.Name)
			if !available {
				reason = link.ErrControlLinesUnsupported.Error()
			}
		default:
			reason = "multiple serial ports match; select one before hardware reset"
		}
	}
	runtime.mu.Lock()
	// Do not overwrite a transport or discovery candidate that appeared while
	// the bounded enumeration was in progress.
	if runtime.session == nil && strings.TrimSpace(runtime.port.Name) == "" &&
		strings.TrimSpace(runtime.connectionCandidate.Name) == "" {
		runtime.resetLinesChecked = now
		runtime.resetLinesAvailable = available
		runtime.resetLinesPort = selected
		runtime.resetLinesReason = reason
	}
	runtime.mu.Unlock()
}

// connectionPhaseLocked derives the operator-facing phase from runtime-owned
// facts. It deliberately does not parse error strings or infer progress in a
// client, so every interface reports the same connection truth.
func (runtime *Runtime) connectionPhaseLocked() string {
	if runtime.connectionState == "close_failed" || len(runtime.retainedClose) != 0 {
		return "blocked"
	}
	if runtime.sessionUsableLocked() {
		return "connected"
	}
	if runtime.paused {
		return "paused"
	}
	if runtime.connecting {
		return "attempting"
	}
	if runtime.connectionState == "reconnecting" {
		if !runtime.connectionNextRetry.IsZero() {
			return "waiting_retry"
		}
		return "queued"
	}
	return "disconnected"
}

// A quarantined or closing session still owns OS cleanup but must not advertise
// authentication or accept application requests. Call while runtime.mu is held.
func (runtime *Runtime) sessionUsableLocked() bool {
	return runtime.session != nil && runtime.connectionState != "close_failed" &&
		runtime.connectionState != "closing" && len(runtime.retainedClose) == 0
}

func cloneHardwareProblems(values []ports.HardwareProblem) []ports.HardwareProblem {
	if len(values) == 0 {
		return nil
	}
	result := make([]ports.HardwareProblem, len(values))
	copy(result, values)
	for index := range result {
		result[index].HardwareIDs = append([]string(nil), values[index].HardwareIDs...)
		result[index].LocationPaths = append([]string(nil), values[index].LocationPaths...)
	}
	return result
}

func hardwareProblemFilter(filter ports.Filter, observed ports.Info) ports.Filter {
	filter.Preferred = mergeObservedDeviceIdentity(filter.Preferred, observed)
	if filter.Port == "" {
		filter.Port = observed.Name
	}
	return filter
}

func (runtime *Runtime) activeUseAtTransportLoss() bool {
	return runtime.activeUseMask.Load() != 0 || runtime.transportLossActive.Load()
}

func (runtime *Runtime) setActiveUseState(bit uint32, active bool) {
	for {
		current := runtime.activeUseMask.Load()
		next := current &^ bit
		if active {
			next = current | bit
		}
		if current == next || runtime.activeUseMask.CompareAndSwap(current, next) {
			break
		}
	}
	// This is the other half of the transport-close handshake. Sequentially
	// consistent atomics guarantee that either the pre-close observer sees the
	// active bit, or a concurrently starting operation sees transportClosing
	// and makes the outcome-unknown latch sticky before it can issue I/O.
	if active {
		runtime.latchStartingActiveUse()
	}
}

func (runtime *Runtime) latchStartingActiveUse() {
	runtime.transportActivityMu.Lock()
	if runtime.transportClosing.Load() {
		runtime.transportLossActive.Store(true)
	}
	runtime.transportActivityMu.Unlock()
}

func (runtime *Runtime) resetTransportLossState() {
	runtime.transportActivityMu.Lock()
	runtime.transportClosing.Store(false)
	runtime.transportLossActive.Store(false)
	runtime.transportActivityMu.Unlock()
}

func (runtime *Runtime) setOutputActivity(kind string, active bool) {
	bit := activeUseMelody
	if kind == "effect" {
		bit = activeUseStatusEffect
	}
	if kind == "strip" {
		bit = activeUseStrip
	}
	runtime.setActiveUseState(bit, active)
}

func (runtime *Runtime) latchActiveUseBeforeTransportClose(
	session *link.Session,
	generation uint64,
) {
	runtime.mu.Lock()
	if runtime.session == session && runtime.generation == generation {
		runtime.transportActivityMu.Lock()
		runtime.transportClosing.Store(true)
		if runtime.activeUseAtTransportLoss() {
			runtime.transportLossActive.Store(true)
		}
		runtime.transportActivityMu.Unlock()
	}
	runtime.mu.Unlock()
}

func (runtime *Runtime) refreshHardwareProblems(activeAtTransportLoss bool) {
	runtime.mu.Lock()
	scan := runtime.hardwareProblemScan
	if scan == nil {
		runtime.mu.Unlock()
		return
	}
	runtime.hardwareProblemEpoch++
	epoch := runtime.hardwareProblemEpoch
	filter := hardwareProblemFilter(runtime.options.Filter, runtime.port)
	runtime.mu.Unlock()

	problems, err := scan(filter)
	if err != nil {
		return
	}
	if activeAtTransportLoss {
		for index := range problems {
			problems[index].Impact = ports.HardwareImpactActiveOutcomeUnknown
		}
	}
	runtime.setHardwareProblemsAtEpoch(problems, epoch)
}

func (runtime *Runtime) setHardwareProblems(problems []ports.HardwareProblem) {
	runtime.setHardwareProblemsAtEpoch(problems, 0)
}

func (runtime *Runtime) setHardwareProblemsAtEpoch(problems []ports.HardwareProblem, epoch uint64) {
	problems = cloneHardwareProblems(problems)
	runtime.mu.Lock()
	if epoch != 0 && epoch != runtime.hardwareProblemEpoch {
		runtime.mu.Unlock()
		return
	}
	previous := runtime.hardwareProblems
	// Absence from Device Manager is not recovery. Retain the last correlated
	// fault until an authenticated application HELLO proves the transport is
	// usable again; attachWhen performs that authoritative clear.
	if epoch != 0 && len(problems) == 0 && len(previous) != 0 && runtime.session == nil {
		runtime.mu.Unlock()
		return
	}
	changed := !sameHardwareProblems(previous, problems)
	runtime.hardwareProblems = problems
	port := runtime.port
	runtime.mu.Unlock()
	if !changed {
		return
	}
	if len(problems) == 0 {
		if len(previous) != 0 {
			runtime.publishEvent(Event{
				Kind: "hardware.recovered", Lifecycle: "recovered",
				State: "healthy", Port: port, Source: "host", Target: "app.clients",
				Text: "controller hardware re-enumerated and authenticated",
			})
		}
		return
	}
	for _, problem := range problems {
		text := fmt.Sprintf(
			"controller hardware problem detected: %s (OS problem %d)",
			problem.Code,
			problem.OSProblemCode,
		)
		if problem.Location != "" {
			text += " at " + problem.Location
		}
		if problem.Impact == ports.HardwareImpactActiveOutcomeUnknown {
			text += "; active operation outcome is unknown"
		}
		metadata := map[string]string{
			"problem":           problem.Code,
			"severity":          problem.Severity,
			"os_problem_number": strconv.FormatUint(uint64(problem.OSProblemCode), 10),
		}
		if problem.DeviceID != "" {
			metadata["device_id"] = problem.DeviceID
		}
		if problem.Location != "" {
			metadata["location"] = problem.Location
		}
		if problem.Impact != "" {
			metadata["impact"] = problem.Impact
		}
		runtime.publishEvent(Event{
			Kind: "hardware.problem", Lifecycle: "detected",
			State: problem.Severity, Reason: problem.Code, Port: port,
			Source: "host", Target: "app.clients", Text: text, Metadata: metadata,
		})
	}
}

func sameHardwareProblems(left, right []ports.HardwareProblem) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].Code != right[index].Code ||
			left[index].Severity != right[index].Severity ||
			left[index].Impact != right[index].Impact ||
			left[index].OSProblemCode != right[index].OSProblemCode ||
			!strings.EqualFold(left[index].DeviceID, right[index].DeviceID) {
			return false
		}
	}
	return true
}

// clearPeerStateLocked removes values whose authority ended with the serial
// session while retaining the last port identity needed for reconnect.
func (runtime *Runtime) clearPeerStateLocked() {
	previous := runtime.programming
	if !runtime.programming.IntentionalUARTRelease {
		runtime.programming.LatchKnown = false
	}
	runtime.touchProgrammingLocked(previous)
	runtime.hello = native.Hello{}
	runtime.status = native.Status{}
	runtime.settings = native.Settings{}
	runtime.boardName = native.BoardName{}
	runtime.haveStatus = false
	runtime.haveSettings = false
	runtime.haveBoardName = false
	runtime.statusUpdated = time.Time{}
	runtime.frontPanel = native.FrontPanel{}
	runtime.haveFrontPanel = false
	runtime.haveFrontPanelSegments = false
	runtime.frontPanelUpdated = time.Time{}
	runtime.statusLED = native.StatusLEDState{}
	runtime.haveStatusLED = false
	runtime.statusLEDUpdated = time.Time{}
	if runtime.statusLEDFlush != nil {
		runtime.statusLEDFlush.Stop()
		runtime.statusLEDFlush = nil
	}
	runtime.haveStatusLEDPublished = false
	runtime.havePWMValues = false
	runtime.pwmValues = native.PWMValues{}
	runtime.pwmUpdated = time.Time{}
	runtime.clearMotionLocked()
}

func (runtime *Runtime) clearMotionLocked() {
	runtime.motion = MotionSnapshot{}
	if runtime.virtualSeatTimer != nil {
		runtime.virtualSeatTimer.Stop()
		runtime.virtualSeatTimer = nil
	}
	runtime.virtualSeats = virtualSeatPositions{}
	for side := range runtime.motionIntentPending {
		runtime.motionIntentToken[side]++
		runtime.motionIntentPending[side] = false
		runtime.motionIntentDeadline[side] = time.Time{}
	}
}

// SetVirtualFrontPanelKey drives a leased native input through firmware.
func (runtime *Runtime) SetVirtualFrontPanelKey(ctx context.Context, key byte, holdMS int, generation uint64) (uint64, error) {
	if key < 1 || key > 4 || (holdMS != 0 && (holdMS < 100 || holdMS > 2000)) {
		return 0, errors.New("key must be 1..4 and hold_ms must be 0 or 100..2000")
	}
	runtime.mu.RLock()
	current := runtime.generation
	supported := runtime.sessionUsableLocked() && runtime.hello.SupportsVirtualKeyHold()
	runtime.mu.RUnlock()
	if !supported {
		return 0, errors.New("bounded key holds require connected Virtual Board firmware that advertises them")
	}
	if generation != 0 && generation != current {
		return 0, errors.New("board connection changed before the key request")
	}
	payload := append([]byte{key - 1}, native.U16(uint16(holdMS))...)
	_, err := runtime.requestAtGeneration(ctx, current, native.OpVirtualKeyHold, payload, native.OpACK)
	return current, err
}

func (runtime *Runtime) SetFilter(filter ports.Filter) {
	runtime.mu.Lock()
	runtime.options.Filter = filter
	runtime.mu.Unlock()
}

func (runtime *Runtime) SetDeviceObserver(
	observer func(ports.Info, native.Hello),
) {
	runtime.mu.Lock()
	runtime.deviceObserver = observer
	runtime.mu.Unlock()
}

// SetConnectionReadyHandler installs an application-service hook that runs
// after authenticated HELLO on every initial connection/reconnect. Device
// identity persistence remains a separate observer.
func (runtime *Runtime) SetConnectionReadyHandler(handler func(ports.Info, native.Hello)) {
	runtime.mu.Lock()
	runtime.connectionReadyHandler = handler
	runtime.mu.Unlock()
}

// SetBeforeDisconnect installs one synchronous host-side fail-safe hook. The
// hook runs while the current serial session is still usable and must return
// promptly; it is never called for a transport that is already detached.
func (runtime *Runtime) SetBeforeDisconnect(observer func(string)) {
	runtime.mu.Lock()
	runtime.beforeDisconnect = observer
	runtime.mu.Unlock()
}

// ApplyOptions updates PC-side transport settings. If a live connection would
// no longer match, it is closed cleanly and authenticated auto-reconnect is
// armed. It never writes controller EEPROM or any board setting.
func (runtime *Runtime) ApplyOptions(options Options) bool {
	closeEpoch, _ := runtime.closeBarrierState()
	runtime.openMu.Lock()
	defer runtime.openMu.Unlock()

	options = normalizedOptions(options)
	runtime.mu.RLock()
	previous := runtime.options
	wasPaused := runtime.paused
	changed := previous != options
	runtime.mu.RUnlock()
	if !changed {
		return false
	}
	previous.ResetOnReconnect = options.ResetOnReconnect
	previous.Filter.Preferred = options.Filter.Preferred
	previous.ReconnectInitialDelay = options.ReconnectInitialDelay
	previous.ReconnectMaximumDelay = options.ReconnectMaximumDelay
	previous.VirtualSeatTravel = options.VirtualSeatTravel
	if previous == options {
		runtime.mu.Lock()
		runtime.options.ResetOnReconnect = options.ResetOnReconnect
		runtime.options.Filter.Preferred = options.Filter.Preferred
		runtime.options.ReconnectInitialDelay = options.ReconnectInitialDelay
		runtime.options.ReconnectMaximumDelay = options.ReconnectMaximumDelay
		if runtime.options.VirtualSeatTravel != options.VirtualSeatTravel {
			runtime.virtualSeats.advance(time.Now(), runtime.options.VirtualSeatTravel)
			runtime.options.VirtualSeatTravel = options.VirtualSeatTravel
		}
		runtime.mu.Unlock()
		runtime.publish(
			"config",
			fmt.Sprintf(
				"runtime configuration applied without reconnect: reset_on_reconnect=%t initial=%s maximum=%s virtual_seat_travel=%s",
				options.ResetOnReconnect,
				options.ReconnectInitialDelay,
				options.ReconnectMaximumDelay,
				options.VirtualSeatTravel,
			),
			native.Frame{},
		)
		return true
	}
	if err := runtime.detachReason(false, "connection configuration changed"); err != nil {
		runtime.mu.Lock()
		runtime.options = options
		runtime.paused = true
		runtime.mu.Unlock()
		runtime.publish("error", "connection configuration close failed: "+err.Error(), native.Frame{})
		return true
	}
	runtime.mu.Lock()
	runtime.options = options
	cleanupBlocked := runtime.connectionState == "close_failed" || len(runtime.retainedClose) != 0
	closeSuperseded := runtime.closeInProgress || runtime.closeEpoch != closeEpoch
	if wasPaused || cleanupBlocked || closeSuperseded {
		runtime.paused = true
		if cleanupBlocked {
			runtime.connectionState = "close_failed"
			runtime.connectionReason = "previous serial close must be retried after connection configuration changed"
		} else {
			runtime.connectionState = "disconnected"
			runtime.connectionReason = "connection configuration changed while automatic connection is paused"
		}
		runtime.connectionUpdated = time.Now()
		runtime.reconnectEpoch++
		runtime.resetIssued = true
		runtime.portRebindAllowed = false
		runtime.mu.Unlock()
		runtime.publish(
			"config",
			"connection configuration changed; automatic connection remains paused",
			native.Frame{},
		)
		return true
	}
	runtime.paused = false
	runtime.connectionState = "reconnecting"
	runtime.connectionReason = "connection configuration changed"
	runtime.connectionUpdated = time.Now()
	runtime.connectionAttemptStart = time.Time{}
	runtime.connectionNextRetry = time.Time{}
	runtime.connectionRetryDelay = 0
	runtime.connectionCandidate = runtime.port
	runtime.reconnectEpoch++
	epoch := runtime.reconnectEpoch
	runtime.resetIssued = true // A configuration reload is not a USB reappearance.
	runtime.portRebindAllowed = false
	runtime.mu.Unlock()
	runtime.publish(
		"config",
		"connection configuration changed; authenticated reconnect armed",
		native.Frame{},
	)
	runtime.publishConnection(
		"reconnecting",
		runtime.Snapshot().Port,
		"connection configuration changed",
	)
	go runtime.autoReconnect(epoch)
	return true
}

func (runtime *Runtime) ResumeAuto() {
	epoch, closing := runtime.closeBarrierState()
	if closing {
		return
	}
	runtime.openMu.Lock()
	defer runtime.openMu.Unlock()
	runtime.mu.Lock()
	if !runtime.closeInProgress && runtime.closeEpoch == epoch &&
		runtime.connectionState != "close_failed" && len(runtime.retainedClose) == 0 {
		runtime.paused = false
	}
	runtime.mu.Unlock()
}

// Connect atomically resumes automatic discovery and authenticates a board.
// A Close that overlaps this request wins: a queued resume may not reopen the
// transport after the close barrier has acknowledged handle release.
func (runtime *Runtime) Connect(ctx context.Context) error {
	epoch, closing := runtime.closeBarrierState()
	if closing {
		return errors.New("serial close is in progress")
	}
	runtime.openMu.Lock()
	defer runtime.openMu.Unlock()
	runtime.mu.Lock()
	if runtime.closeInProgress || runtime.closeEpoch != epoch {
		runtime.mu.Unlock()
		return errors.New("serial close superseded the connection request")
	}
	if runtime.connectionState == "close_failed" || len(runtime.retainedClose) != 0 {
		reason := runtime.connectionReason
		runtime.paused = true
		runtime.mu.Unlock()
		return fmt.Errorf("previous serial close must be retried before reconnect: %s", reason)
	}
	runtime.paused = false
	runtime.mu.Unlock()
	return runtime.ensureConnected(ctx)
}

func (runtime *Runtime) closeBarrierState() (uint64, bool) {
	runtime.mu.RLock()
	defer runtime.mu.RUnlock()
	return runtime.closeEpoch, runtime.closeInProgress
}

// Reconnect deliberately releases the application UART, publishes the full
// lifecycle transition, and authenticates a fresh application HELLO. It is
// used after an acknowledged MCU reset; that expected transition must not
// consume the physical-reappearance DTR reset policy.
func (runtime *Runtime) Reconnect(ctx context.Context, reason string) error {
	closeEpoch, closing := runtime.closeBarrierState()
	if closing {
		return errors.New("serial close is in progress")
	}
	runtime.openMu.Lock()
	defer runtime.openMu.Unlock()

	if strings.TrimSpace(reason) == "" {
		reason = "reconnect requested by host"
	}
	runtime.mu.RLock()
	cleanupBlocked := runtime.connectionState == "close_failed" || len(runtime.retainedClose) != 0
	closeSuperseded := runtime.closeInProgress || runtime.closeEpoch != closeEpoch
	cleanupReason := runtime.connectionReason
	runtime.mu.RUnlock()
	if closeSuperseded {
		return errors.New("serial close superseded the reconnect request")
	}
	if cleanupBlocked {
		return fmt.Errorf("previous serial close must be retried before reconnect: %s", cleanupReason)
	}
	closeErr := runtime.detachReason(false, reason)
	if closeErr != nil {
		return closeErr
	}
	runtime.mu.Lock()
	runtime.paused = false
	runtime.connectionState = "reconnecting"
	runtime.connectionReason = reason
	runtime.connectionUpdated = time.Now()
	runtime.connectionAttemptStart = time.Time{}
	runtime.connectionNextRetry = time.Time{}
	runtime.connectionRetryDelay = 0
	runtime.connectionCandidate = runtime.port
	runtime.reconnectEpoch++
	epoch := runtime.reconnectEpoch
	runtime.resetIssued = true
	runtime.portRebindAllowed = false
	port := runtime.port
	runtime.mu.Unlock()
	runtime.publishConnection("reconnecting", port, reason)
	connectErr := runtime.ensureConnected(ctx)
	if connectErr != nil {
		go runtime.autoReconnect(epoch)
	}
	return errors.Join(closeErr, connectErr)
}

func (runtime *Runtime) EnsureConnected(ctx context.Context) error {
	// Serialise every open/authenticate/attach sequence. In particular, a
	// failed cleanup owner must be installed before another sequence can create
	// a second transport which targets the same OS device.
	runtime.openMu.Lock()
	defer runtime.openMu.Unlock()
	return runtime.ensureConnected(ctx)
}

func (runtime *Runtime) ensureConnected(ctx context.Context) error {
	if runtime.beforeConnectAdmission != nil {
		runtime.beforeConnectAdmission()
	}
	runtime.mu.Lock()
	// Connect and Reconnect perform an earlier epoch check while holding
	// openMu, but Close can begin immediately after that check. Admission must
	// therefore be decided in the same critical section that publishes the
	// cancellation slot, so Close either rejects this attempt or observes and
	// joins it.
	if runtime.closeInProgress {
		runtime.mu.Unlock()
		return errors.New("serial close is in progress")
	}
	if len(runtime.retainedClose) != 0 {
		reason := runtime.connectionReason
		runtime.mu.Unlock()
		return fmt.Errorf("previous serial close must be retried before reconnect: %s", reason)
	}
	if runtime.session != nil {
		state := runtime.connectionState
		reason := runtime.connectionReason
		runtime.mu.Unlock()
		if state == "close_failed" {
			return fmt.Errorf("previous serial close must be retried before reconnect: %s", reason)
		}
		return nil
	}
	if runtime.paused {
		runtime.mu.Unlock()
		return errors.New("automatic connection is paused")
	}
	if runtime.connecting {
		runtime.mu.Unlock()
		return nil
	}
	runtime.connecting = true
	runtime.connectionAttempt++
	runtime.connectionAttemptStart = time.Now()
	runtime.connectionNextRetry = time.Time{}
	runtime.connectionRetryDelay = 0
	runtime.connectionCandidate = ports.Info{}
	connectContext, cancelConnect := context.WithCancel(ctx)
	connectDone := make(chan struct{})
	runtime.connectCancel = cancelConnect
	runtime.connectDone = connectDone
	options := runtime.options
	runtime.publishEvent(runtime.connectionProgressEventLocked("attempting"))
	runtime.mu.Unlock()

	defer func() {
		cancelConnect()
		runtime.mu.Lock()
		if runtime.connectDone == connectDone {
			runtime.connecting = false
			runtime.connectCancel = nil
			runtime.connectDone = nil
		}
		runtime.mu.Unlock()
		close(connectDone)
	}()

	result, err := runtime.autoOpen(connectContext, runtime.discoveryOptions(options))
	if result.Port.Name != "" {
		runtime.mu.Lock()
		runtime.connectionCandidate = result.Port
		runtime.mu.Unlock()
	}
	if err != nil {
		if result.Session != nil {
			return runtime.retainFailedOpen(result, err)
		}
		runtime.refreshHardwareProblems(runtime.activeUseAtTransportLoss())
		return err
	}
	attached := runtime.attachWhen(result, func() bool {
		return !runtime.paused && runtime.connectDone == connectDone &&
			connectContext.Err() == nil
	})
	if !attached {
		cleanupReason := errors.New("connection attempt was cancelled by host")
		if err := connectContext.Err(); err != nil {
			cleanupReason = err
		}
		if closeErr := result.Session.Close(); closeErr != nil {
			return runtime.retainFailedOpen(result, errors.Join(
				cleanupReason,
				fmt.Errorf("close rejected connection %s: %w", result.Port.Name, closeErr),
			))
		}
		return cleanupReason
	}
	return nil
}

func (runtime *Runtime) retainFailedOpen(result link.OpenResult, cause error) error {
	if result.Session == nil {
		return cause
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.session == nil || runtime.session == result.Session {
		runtime.session = result.Session
		runtime.port = result.Port
	} else {
		// openMu makes this an exceptional defensive path, but ownership must
		// remain lossless even if a future caller introduces another attachment
		// source. Runtime.Close drains every retained transport before reporting
		// success.
		alreadyRetained := false
		for _, retained := range runtime.retainedClose {
			if retained.Session == result.Session {
				alreadyRetained = true
				break
			}
		}
		if !alreadyRetained {
			runtime.retainedClose = append(runtime.retainedClose, result)
		}
	}
	runtime.generation++
	runtime.reconnectEpoch++
	runtime.clearPeerStateLocked()
	runtime.paused = true
	runtime.connectionState = "close_failed"
	runtime.connectionReason = cause.Error()
	runtime.connectionUpdated = time.Now()
	runtime.portRebindAllowed = false
	return cause
}

func (runtime *Runtime) Open(ctx context.Context, name string) error {
	closeEpoch, closing := runtime.closeBarrierState()
	if closing {
		return errors.New("serial close is in progress")
	}
	runtime.openMu.Lock()
	defer runtime.openMu.Unlock()
	runtime.mu.RLock()
	cleanupBlocked := runtime.connectionState == "close_failed" || len(runtime.retainedClose) != 0
	closeSuperseded := runtime.closeInProgress || runtime.closeEpoch != closeEpoch
	cleanupReason := runtime.connectionReason
	runtime.mu.RUnlock()
	if closeSuperseded {
		return errors.New("serial close superseded the open request")
	}
	if cleanupBlocked {
		return fmt.Errorf("previous serial close must be retried before opening %s: %s", name, cleanupReason)
	}

	if link.IsNetworkEndpoint(name) {
		openContext, openDone, finishOpen, err := runtime.beginOpenAttempt(ctx, closeEpoch, name)
		if err != nil {
			return err
		}
		defer finishOpen()
		runtime.mu.RLock()
		options := runtime.options
		runtime.mu.RUnlock()
		result, err := runtime.openAuthenticated(
			openContext,
			ports.Info{Name: name, Product: productidentity.DefaultAppTitle() + " Virtual Board"},
			link.DiscoveryOptions{
				BaudRate: options.BaudRate, StartupWait: options.StartupWait,
				RequestTimeout: options.RequestTimeout,
				HelloAttempts:  options.HelloAttempts,
				ResetAfterOpen: runtime.resetAfterOpen,
			},
		)
		if result.Port.Name != "" {
			runtime.mu.Lock()
			runtime.connectionCandidate = result.Port
			runtime.mu.Unlock()
		}
		if err != nil {
			if result.Session != nil {
				return runtime.retainFailedOpen(result, err)
			}
			return err
		}
		return runtime.replaceWithOpened(result, runtime.openAttemptAllowed(
			openContext, openDone, closeEpoch,
		))
	}
	selector, err := ports.ParseSelector(name)
	if err != nil {
		return err
	}
	// Opening the device already owned by this primary is an idempotent select,
	// not a second serial open. Secondary programmer clients use this path to
	// confirm an explicit COM/friendly-name/VID:PID selector before delegating.
	current := runtime.Snapshot()
	if current.Connected && current.ConnectionState == "close_failed" {
		return fmt.Errorf(
			"previous serial close must be retried before opening %s: %s",
			name,
			current.ConnectionReason,
		)
	}
	if current.Connected &&
		len(ports.Candidates([]ports.Info{current.Port}, selector)) == 1 {
		runtime.mu.Lock()
		if runtime.closeInProgress || runtime.closeEpoch != closeEpoch {
			runtime.mu.Unlock()
			return errors.New("serial close superseded the open request")
		}
		runtime.paused = false
		runtime.mu.Unlock()
		return nil
	}
	all, err := ports.List()
	if err != nil {
		return err
	}
	candidates := ports.Candidates(all, selector)
	if len(candidates) == 0 {
		return fmt.Errorf("serial device %q was not found", name)
	}
	if len(candidates) > 1 {
		return &ports.AmbiguousError{
			Candidates: append([]ports.Info(nil), candidates...),
		}
	}

	runtime.mu.RLock()
	options := runtime.options
	runtime.mu.RUnlock()
	openContext, openDone, finishOpen, err := runtime.beginOpenAttempt(ctx, closeEpoch, name)
	if err != nil {
		return err
	}
	defer finishOpen()
	result, err := runtime.openAuthenticated(openContext, candidates[0], link.DiscoveryOptions{
		BaudRate: options.BaudRate, StartupWait: options.StartupWait,
		RequestTimeout: options.RequestTimeout,
		HelloAttempts:  options.HelloAttempts,
		ResetAfterOpen: runtime.resetAfterOpen,
	})
	runtime.mu.Lock()
	runtime.connectionCandidate = candidates[0]
	if result.Port.Name != "" {
		runtime.connectionCandidate = result.Port
	}
	runtime.mu.Unlock()
	if err != nil {
		if result.Session != nil {
			return runtime.retainFailedOpen(result, err)
		}
		return err
	}
	return runtime.replaceWithOpened(result, runtime.openAttemptAllowed(
		openContext, openDone, closeEpoch,
	))
}

// beginOpenAttempt makes an explicit Open transport acquisition visible to
// Close before the OS handle can be created. The caller holds openMu for the
// lifetime of this operation, so the shared connect slot cannot be replaced by
// another discovery or explicit-open attempt before finishOpen runs.
func (runtime *Runtime) beginOpenAttempt(
	ctx context.Context,
	closeEpoch uint64,
	name string,
) (context.Context, chan struct{}, func(), error) {
	runtime.mu.Lock()
	if runtime.closeInProgress || runtime.closeEpoch != closeEpoch {
		runtime.mu.Unlock()
		return nil, nil, nil, errors.New("serial close superseded the open request")
	}
	if runtime.connectionState == "close_failed" || len(runtime.retainedClose) != 0 {
		reason := runtime.connectionReason
		runtime.paused = true
		runtime.mu.Unlock()
		return nil, nil, nil, fmt.Errorf(
			"previous serial close must be retried before opening %s: %s",
			name,
			reason,
		)
	}
	openContext, cancelOpen := context.WithCancel(ctx)
	openDone := make(chan struct{})
	runtime.connecting = true
	runtime.connectionAttempt++
	runtime.connectionAttemptStart = time.Now()
	runtime.connectionNextRetry = time.Time{}
	runtime.connectionRetryDelay = 0
	runtime.connectionCandidate = ports.Info{Name: name}
	runtime.connectCancel = cancelOpen
	runtime.connectDone = openDone
	runtime.publishEvent(runtime.connectionProgressEventLocked("attempting"))
	runtime.mu.Unlock()

	finishOpen := func() {
		cancelOpen()
		runtime.mu.Lock()
		if runtime.connectDone == openDone {
			runtime.connecting = false
			runtime.connectCancel = nil
			runtime.connectDone = nil
		}
		runtime.mu.Unlock()
		close(openDone)
	}
	return openContext, openDone, finishOpen, nil
}

func (runtime *Runtime) openAttemptAllowed(
	ctx context.Context,
	openDone chan struct{},
	closeEpoch uint64,
) func() bool {
	return func() bool {
		return !runtime.closeInProgress && runtime.closeEpoch == closeEpoch &&
			runtime.connectDone == openDone && ctx.Err() == nil
	}
}

func (runtime *Runtime) replaceWithOpened(result link.OpenResult, allowed func() bool) error {
	runtime.mu.RLock()
	accepted := allowed == nil || allowed()
	runtime.mu.RUnlock()
	if !accepted {
		return runtime.rejectOpened(result, errors.New("serial close superseded the open request"))
	}
	if runtime.currentSession() != nil {
		if err := runtime.detachReason(false, "port changed by host"); err != nil {
			cleanupErr := result.Session.Close()
			if cleanupErr != nil {
				return runtime.retainFailedOpen(result, errors.Join(
					fmt.Errorf("close current serial session: %w", err),
					fmt.Errorf("close authenticated replacement %s: %w", result.Port.Name, cleanupErr),
				))
			}
			return fmt.Errorf("close current serial session: %w", err)
		}
	}
	runtime.mu.Lock()
	runtime.paused = false
	runtime.mu.Unlock()
	return runtime.attachOpened(result, allowed)
}

func (runtime *Runtime) attachOpened(result link.OpenResult, allowed func() bool) error {
	if runtime.attachWhen(result, allowed) {
		return nil
	}
	return runtime.rejectOpened(
		result,
		errors.New("authenticated connection could not claim runtime ownership"),
	)
}

func (runtime *Runtime) rejectOpened(result link.OpenResult, reason error) error {
	if err := result.Session.Close(); err != nil {
		return runtime.retainFailedOpen(result, errors.Join(
			reason,
			fmt.Errorf("close unclaimed connection %s: %w", result.Port.Name, err),
		))
	}
	return reason
}

func (runtime *Runtime) Close() error {
	runtime.closeMu.Lock()
	defer runtime.closeMu.Unlock()
	runtime.cancelDisplaySchedules()
	runtime.stopMediaTimeline()
	// A reconnect attempt owns the serial handle before it becomes the active
	// session. Pause first so it cannot attach, then cancel and join it. The
	// close response is therefore an actual handle-release barrier rather than
	// merely a disconnected snapshot transition.
	runtime.mu.Lock()
	runtime.closeEpoch++
	runtime.closeInProgress = true
	runtime.paused = true
	cancelConnect := runtime.connectCancel
	connectDone := runtime.connectDone
	runtime.mu.Unlock()
	if cancelConnect != nil {
		cancelConnect()
	}
	if connectDone != nil {
		<-connectDone
	}
	// openDone joins authentication and cleanup before this lock is available.
	// Joining openMu also orders non-transport selector work behind the barrier.
	runtime.openMu.Lock()
	err := errors.Join(runtime.detach(true), runtime.closeRetained())
	runtime.openMu.Unlock()
	if runtime.afterCloseOpenUnlock != nil {
		runtime.afterCloseOpenUnlock()
	}
	runtime.mu.Lock()
	runtime.closeInProgress = false
	runtime.mu.Unlock()
	return err
}

func (runtime *Runtime) closeRetained() error {
	runtime.detachMu.Lock()
	defer runtime.detachMu.Unlock()

	runtime.mu.RLock()
	retained := append([]link.OpenResult(nil), runtime.retainedClose...)
	runtime.mu.RUnlock()
	var closeErr error
	for _, result := range retained {
		if result.Session == nil {
			continue
		}
		if err := result.Session.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("close retained session %s: %w", result.Port.Name, err))
			continue
		}
		runtime.mu.Lock()
		for index, pending := range runtime.retainedClose {
			if pending.Session == result.Session {
				runtime.retainedClose = append(runtime.retainedClose[:index], runtime.retainedClose[index+1:]...)
				break
			}
		}
		runtime.mu.Unlock()
	}
	if closeErr != nil {
		runtime.mu.Lock()
		runtime.paused = true
		runtime.connectionState = "close_failed"
		runtime.connectionReason = closeErr.Error()
		runtime.connectionUpdated = time.Now()
		runtime.portRebindAllowed = false
		runtime.mu.Unlock()
	}
	return closeErr
}

func (runtime *Runtime) Request(
	ctx context.Context,
	opcode byte,
	payload []byte,
	expected ...byte,
) (native.Frame, error) {
	if err := ctx.Err(); err != nil {
		return native.Frame{}, err
	}
	zeroPWM := opcode == native.OpPWMAllOff && len(payload) == 0 || opcode == native.OpPWMSet && len(payload) == 3 && payload[0] < appconfig.PWMChannelCount && payload[1] == 0 && payload[2] == 0
	if zeroPWM {
		runtime.cancelPWMAction()
	} else if opcode == native.OpPWMSet {
		epoch := runtime.pwmActionEpoch.Load()
		release, err := runtime.acquirePWMAction(ctx)
		if err != nil {
			return native.Frame{}, err
		}
		defer release()
		bound, cleanup, err := runtime.bindPWMActionContext(ctx, epoch)
		if err != nil {
			return native.Frame{}, err
		}
		defer cleanup()
		ctx = bound
	}
	runtime.mu.RLock()
	generation := runtime.generation
	runtime.mu.RUnlock()
	return runtime.requestAtGeneration(ctx, generation, opcode, payload, expected...)
}

// requestAtGeneration pins one request and its observation to the exact
// authenticated transport generation. It cannot fall through to a replacement
// board if the old request completes after reconnect.
func (runtime *Runtime) requestAtGeneration(
	ctx context.Context,
	generation uint64,
	opcode byte,
	payload []byte,
	expected ...byte,
) (native.Frame, error) {
	return runtime.requestAtGenerationPriority(ctx, generation, link.RequestPriorityNormal, opcode, payload, expected...)
}

func (runtime *Runtime) requestAtGenerationPriority(
	ctx context.Context,
	generation uint64,
	priority link.RequestPriority,
	opcode byte,
	payload []byte,
	expected ...byte,
) (native.Frame, error) {
	segmentUnlock, err := runtime.guardSegmentRequest(ctx, opcode, payload)
	if err != nil {
		return native.Frame{}, err
	}
	defer segmentUnlock()
	if err := runtime.rejectMediaTimelineConflict(ctx, opcode); err != nil {
		return native.Frame{}, err
	}
	if err := runtime.rejectExclusiveMediaControl(ctx, opcode); err != nil {
		return native.Frame{}, err
	}
	if err := runtime.rejectEmergencyStopCommand(opcode, payload); err != nil {
		return native.Frame{}, err
	}
	if opcode == native.OpAddressableLED && runtime.activeUseMask.Load()&(activeUseMacroPlayback|activeUseMacroRecording) != 0 {
		return native.Frame{}, errors.New("stop macro recording/playback before sending strip frames; WS2811 blocks the MCU clock interrupts")
	}
	runtime.mu.RLock()
	if runtime.generation != generation {
		runtime.mu.RUnlock()
		return native.Frame{}, fmt.Errorf("connection generation %d is no longer active", generation)
	}
	if runtime.session == nil {
		runtime.mu.RUnlock()
		return native.Frame{}, errors.New("device is not connected")
	}
	if !runtime.sessionUsableLocked() {
		runtime.mu.RUnlock()
		return native.Frame{}, link.ErrClosed
	}
	session := runtime.session
	runtime.mu.RUnlock()
	traceEpoch := runtime.pwmTraceAdmission(opcode, payload)
	if ctx.Value(emergencySafetyContextKey{}) != nil {
		priority = link.RequestPrioritySafety
	}
	if opcode == native.OpPWMSet {
		if guard, ok := ctx.Value(rfRollGuardKey{}).(func() error); ok {
			ctx = link.WithRequestWriteGuard(ctx, guard)
		}
	}
	ctx = runtime.guardMotionHoldWrite(ctx, generation, opcode, payload)
	wirePayload, err := runtime.stripWirePayload(ctx, opcode, payload)
	if err != nil {
		return native.Frame{}, err
	}
	frame, err := session.RequestWithPriority(ctx, priority, opcode, wirePayload, expected...)
	if errors.Is(err, link.ErrTimelineReserved) {
		return native.Frame{}, &ResourceBusyError{Resource: "serial_channel", Owner: "media_timeline",
			Message: "serial channel reserved for prepared playback; pause before issuing live commands"}
	}
	if err != nil {
		return native.Frame{}, err
	}
	runtime.mu.RLock()
	current := runtime.generation == generation && runtime.session == session
	runtime.mu.RUnlock()
	if !current {
		return native.Frame{}, fmt.Errorf("connection generation %d changed while the request was in flight", generation)
	}
	if _, observed := runtime.observeAtGeneration(frame, generation); !observed {
		return native.Frame{}, fmt.Errorf("connection generation %d changed before its response could be observed", generation)
	}
	runtime.observePWMWriteAck(ctx, traceEpoch, generation, opcode, payload, frame)
	return frame, nil
}

func (runtime *Runtime) Command(
	ctx context.Context,
	opcode byte,
	payload []byte,
) error {
	motionSide, motionValue, tracksMotion := motionIntentFromCommand(opcode, payload)
	var motionToken uint64
	if tracksMotion {
		motionToken = runtime.beginMotionIntent(motionSide, motionValue)
	}
	frame, err := runtime.Request(ctx, opcode, payload, native.OpACK)
	if err != nil {
		if tracksMotion {
			runtime.rollbackMotionIntent(motionSide, motionToken)
		}
		return err
	}
	runtime.publishCommandEvidence(acknowledgedCommandEvidence(ctx, opcode, payload, frame))
	return nil
}

const motionIntentTimeout = time.Second

func motionIntentFromCommand(opcode byte, payload []byte) (byte, string, bool) {
	if opcode != native.OpRelaySide || len(payload) != 2 || payload[0] > 1 || payload[1] > 2 {
		return 0, "", false
	}
	return payload[0], motionName(payload[1]), true
}

func motionName(value byte) string {
	switch value {
	case 1:
		return "up"
	case 2:
		return "down"
	default:
		return "stop"
	}
}

func motionAppliedFromMask(mask byte, side byte) string {
	directionBit := side * 2
	enableBit := directionBit + 1
	if mask&(1<<enableBit) == 0 {
		return "stop"
	}
	if mask&(1<<directionBit) != 0 {
		return "down"
	}
	return "up"
}

func (runtime *Runtime) motionSideLocked(side byte) *MotionSideState {
	if side == 1 {
		return &runtime.motion.Right
	}
	return &runtime.motion.Left
}

func motionPresentationEqual(left, right MotionSideState) bool {
	return left.Requested == right.Requested &&
		left.Applied == right.Applied &&
		left.Transitioning == right.Transitioning
}

func (runtime *Runtime) stampMotionLocked(state *MotionSideState, now time.Time) {
	runtime.motionRevision++
	state.Revision = runtime.motionRevision
	state.UpdatedAt = now
}

func (runtime *Runtime) beginMotionIntent(side byte, requested string) uint64 {
	now := time.Now()
	runtime.mu.Lock()
	runtime.motionIntentToken[side]++
	token := runtime.motionIntentToken[side]
	state := runtime.motionSideLocked(side)
	before := *state
	if state.Applied == "" {
		state.Applied = motionAppliedFromMask(runtime.status.ActiveRelays, side)
	}
	state.Requested = requested
	state.Transitioning = state.Applied != requested
	runtime.motionIntentPending[side] = state.Transitioning
	if state.Transitioning {
		runtime.motionIntentDeadline[side] = now.Add(motionIntentTimeout)
	} else {
		runtime.motionIntentDeadline[side] = time.Time{}
	}
	changed := !motionPresentationEqual(before, *state)
	if changed {
		runtime.stampMotionLocked(state, now)
	}
	next := *state
	runtime.mu.Unlock()
	if changed {
		runtime.publishMotionState(side, next, "host")
	}
	return token
}

func (runtime *Runtime) rollbackMotionIntent(side byte, token uint64) {
	now := time.Now()
	runtime.mu.Lock()
	if runtime.motionIntentToken[side] != token {
		runtime.mu.Unlock()
		return
	}
	state := runtime.motionSideLocked(side)
	before := *state
	state.Requested = state.Applied
	state.Transitioning = false
	runtime.motionIntentPending[side] = false
	runtime.motionIntentDeadline[side] = time.Time{}
	changed := !motionPresentationEqual(before, *state)
	if changed {
		runtime.stampMotionLocked(state, now)
	}
	next := *state
	runtime.mu.Unlock()
	if changed {
		runtime.publishMotionState(side, next, "host")
	}
}

// reconcileMotionLocked consumes authoritative electrical feedback without
// collapsing or delaying the raw relay event. A pending semantic request stays
// visible through the board's break-before-make edge and settles only when the
// requested direction is physically applied (or the bounded intent expires).
func (runtime *Runtime) reconcileMotionLocked(mask byte, now time.Time) {
	if runtime.hello.BuildFeatures&native.BuildFeatureNativeHAL != 0 &&
		runtime.hello.Capabilities&native.CapabilityRelayMotion != 0 {
		runtime.virtualSeats.observe(mask, now, runtime.options.VirtualSeatTravel)
		runtime.scheduleVirtualSeatSampleLocked()
	}
	for side := byte(0); side < 2; side++ {
		state := runtime.motionSideLocked(side)
		before := *state
		state.Applied = motionAppliedFromMask(mask, side)
		if state.Requested == "" {
			state.Requested = state.Applied
		}
		if runtime.motionIntentPending[side] {
			if state.Applied == state.Requested ||
				(!runtime.motionIntentDeadline[side].IsZero() && !now.Before(runtime.motionIntentDeadline[side])) {
				if state.Applied != state.Requested {
					state.Requested = state.Applied
				}
				state.Transitioning = false
				runtime.motionIntentPending[side] = false
				runtime.motionIntentDeadline[side] = time.Time{}
			} else {
				state.Transitioning = true
			}
		} else {
			state.Requested = state.Applied
			state.Transitioning = false
		}
		if motionPresentationEqual(before, *state) {
			continue
		}
		runtime.stampMotionLocked(state, now)
		runtime.publishMotionState(side, *state, "board")
	}
}

func (runtime *Runtime) publishMotionState(side byte, state MotionSideState, source string) {
	name := map[bool]string{true: "right", false: "left"}[side == 1]
	runtime.publishEvent(Event{
		Kind: "motion.changed", Stream: EventStreamState,
		Text:   fmt.Sprintf("seat %s requested=%s applied=%s transitioning=%t", name, state.Requested, state.Applied, state.Transitioning),
		Source: source, Target: "app.clients", MessageType: "event",
		Metadata: map[string]string{
			"side":          name,
			"requested":     state.Requested,
			"applied":       state.Applied,
			"transitioning": strconv.FormatBool(state.Transitioning),
			"revision":      strconv.FormatUint(state.Revision, 10),
		},
	})
}

// SetRelay applies one relay mutation and, for the directly latched general
// outputs R5..R8, requires an authoritative STATUS readback before returning
// success. The board emits a changed-only relay event as well, but that event
// may arrive after the ACK. Relying on it alone leaves HTTP, IPC, library, and
// UI callers briefly observing the previous relay mask after a successful
// command response.
//
// R1..R4 remain ACK-based because their direction/enable changes may be
// deliberately deferred by the break-before-make motion sequencer.
func (runtime *Runtime) SetRelay(ctx context.Context, index byte, active bool) error {
	payload, err := native.RelayPayload(index, active)
	if err != nil {
		return err
	}
	if err := runtime.Command(ctx, native.OpRelaySet, payload); err != nil {
		return err
	}
	if index < 4 {
		return nil
	}
	status, err := runtime.RefreshStatus(ctx)
	if err != nil {
		return fmt.Errorf(
			"confirm acknowledged relay R%d %s: %w",
			index+1,
			onOff(active),
			err,
		)
	}
	bit := byte(1 << index)
	readbackActive := status.ActiveRelays&bit != 0
	if readbackActive != active {
		return fmt.Errorf(
			"relay R%d command was acknowledged but STATUS readback mask 0x%02X reports it %s",
			index+1,
			status.ActiveRelays,
			onOff(readbackActive),
		)
	}
	return nil
}

func acknowledgedCommandEvidence(ctx context.Context, opcode byte, payload []byte, frame native.Frame) CommandEvidence {
	deviceMicros, timed := native.ResponseDeviceMicros(frame)
	return CommandEvidence{
		Opcode: opcode, Payload: append([]byte(nil), payload...),
		DeviceMicros: deviceMicros, Timed: timed, ObservedAt: time.Now(),
		Source: CommandSourceFromContext(ctx),
	}
}

func (runtime *Runtime) publishCommandEvidence(evidence CommandEvidence) {
	runtime.commandObserverMu.RLock()
	observers := make([]func(CommandEvidence), 0, len(runtime.commandObservers))
	for _, observer := range runtime.commandObservers {
		observers = append(observers, observer)
	}
	runtime.commandObserverMu.RUnlock()
	for _, observer := range observers {
		copyEvidence := evidence
		copyEvidence.Payload = append([]byte(nil), evidence.Payload...)
		observer(copyEvidence)
	}
}

func (runtime *Runtime) RefreshFrontPanel(ctx context.Context) (native.FrontPanel, error) {
	frame, err := runtime.Request(ctx, native.OpFrontPanelGet, nil, native.OpFrontPanel)
	if err != nil {
		return native.FrontPanel{}, err
	}
	panel, err := native.ParseFrontPanel(frame.Payload)
	if err != nil {
		return native.FrontPanel{}, err
	}
	// The response observer has already installed the exact panel snapshot.
	// Publish a state edge as well so every subscribed client receives the new
	// authority; the client that requested the read must not be the only one to
	// leave its stale/manual-refresh state.
	runtime.PublishStructuredEvent(Event{
		Kind: "front_panel.changed", Stream: EventStreamState,
		Text: "exact front-panel state refreshed",
	})
	return panel, nil
}

func (runtime *Runtime) WriteRaw(data []byte) error {
	if runtime.emergencyStop.Load() {
		return ErrEmergencyStopActive
	}
	if runtime.activeUseMask.Load()&(activeUseMacroPlayback|activeUseMacroRecording) != 0 {
		return errors.New("raw UART writes are unavailable during macro recording/playback")
	}
	session := runtime.currentSession()
	if session == nil {
		return errors.New("device is not connected")
	}
	return session.WriteRaw(data)
}

func (runtime *Runtime) PulseReset(ctx context.Context) error {
	return runtime.PulseResetFor(ctx, 120*time.Millisecond)
}

func (runtime *Runtime) PulseResetFor(ctx context.Context, duration time.Duration) error {
	return runtime.PulseResetPortFor(ctx, "", duration)
}

func (runtime *Runtime) PulseResetPortFor(ctx context.Context, name string, duration time.Duration) error {
	closeEpoch, closing := runtime.closeBarrierState()
	if closing {
		return errors.New("serial close is in progress")
	}
	runtime.openMu.Lock()
	defer runtime.openMu.Unlock()
	runtime.mu.RLock()
	closeSuperseded := runtime.closeInProgress || runtime.closeEpoch != closeEpoch
	cleanupBlocked := runtime.connectionState == "close_failed" || len(runtime.retainedClose) != 0
	cleanupReason := runtime.connectionReason
	runtime.mu.RUnlock()
	if closeSuperseded {
		return errors.New("serial close superseded the reset request")
	}
	if cleanupBlocked {
		return fmt.Errorf("previous serial close must be retried before resetting: %s", cleanupReason)
	}
	resetContext, _, finishReset, err := runtime.beginResetAttempt(ctx, closeEpoch)
	if err != nil {
		return err
	}
	defer finishReset()

	session := runtime.currentSession()
	snapshot := runtime.Snapshot()
	name = strings.TrimSpace(name)
	if session != nil && (name == "" || strings.EqualFold(name, snapshot.Port.Name)) {
		port := snapshot.Port
		runtime.publishResetLifecycle("started", port, duration, nil)
		runtime.publish("tx", "pulsing DTR reset", native.Frame{})
		err := session.PulseReset(resetContext, duration)
		runtime.publishResetLifecycle("completed", port, duration, err)
		return err
	}

	// A failed Urclock attempt can leave the primary intentionally paused with
	// no authenticated session. DTR is precisely the recovery mechanism for
	// that state, so use the remembered physical port without requiring HELLO.
	if name == "" {
		name = strings.TrimSpace(snapshot.Port.Name)
	}
	if name == "" {
		name = strings.TrimSpace(snapshot.ConnectionCandidate.Name)
	}
	resetAvailable, resetPort, _ := runtime.ResetLinesCapability()
	if name == "" && resetAvailable {
		name = strings.TrimSpace(resetPort.Name)
	}
	if name == "" {
		runtime.mu.RLock()
		filter := runtime.options.Filter
		runtime.mu.RUnlock()
		all, listErr := listResetPorts()
		if listErr != nil {
			return fmt.Errorf("enumerate serial devices for DTR reset: %w", listErr)
		}
		candidates := ports.Candidates(all, filter)
		switch len(candidates) {
		case 0:
			return errors.New("DTR reset requires a connected, selected, or uniquely matching serial port")
		case 1:
			name = candidates[0].Name
			runtime.mu.Lock()
			runtime.connectionCandidate = candidates[0]
			runtime.mu.Unlock()
		default:
			return &ports.AmbiguousError{Candidates: append([]ports.Info(nil), candidates...)}
		}
	}
	if name == "" {
		return errors.New("DTR reset requires a connected, selected, or uniquely matching serial port")
	}
	if link.IsNetworkEndpoint(name) {
		return link.ErrControlLinesUnsupported
	}
	port := snapshot.ConnectionCandidate
	if resetPort.Name != "" && strings.EqualFold(resetPort.Name, name) {
		port = resetPort
	}
	if port.Name == "" || !strings.EqualFold(port.Name, name) {
		port = ports.Info{Name: name}
	}
	runtime.publishResetLifecycle("started", port, duration, nil)
	runtime.mu.RLock()
	baudRate := runtime.options.BaudRate
	runtime.mu.RUnlock()
	temporary, err := openResetSession(resetContext, name, baudRate)
	if err != nil {
		openErr := fmt.Errorf("open remembered port %s for DTR reset: %w", name, err)
		runtime.publishResetLifecycle("failed", port, duration, openErr)
		if temporary != nil {
			return runtime.retainFailedOpen(link.OpenResult{
				Session: temporary,
				Port:    ports.Info{Name: name},
			}, openErr)
		}
		return openErr
	}
	runtime.publish("tx", "pulsing DTR reset before application authentication", native.Frame{})
	pulseErr := temporary.PulseReset(resetContext, duration)
	closeErr := temporary.Close()
	if closeErr != nil {
		combined := errors.Join(pulseErr, fmt.Errorf("close remembered reset port %s: %w", name, closeErr))
		runtime.publishResetLifecycle("failed", port, duration, combined)
		return runtime.retainFailedOpen(link.OpenResult{
			Session: temporary,
			Port:    ports.Info{Name: name},
		}, combined)
	}
	runtime.publishResetLifecycle("completed", port, duration, pulseErr)
	return pulseErr
}

func (runtime *Runtime) publishResetLifecycle(
	lifecycle string,
	port ports.Info,
	duration time.Duration,
	cause error,
) {
	state := "succeeded"
	severity := "info"
	reason := ""
	if lifecycle == "started" {
		state = "running"
	} else if cause != nil {
		lifecycle = "failed"
		state = "failed"
		severity = "error"
		reason = cause.Error()
	}
	runtime.publishEvent(Event{
		Kind: "reset.lines", Stream: EventStreamState,
		Lifecycle: lifecycle, State: state, Port: port, Reason: reason,
		Source: "host", Target: "app.clients", Severity: severity,
		Metadata: map[string]string{
			"port":     port.Name,
			"pulse_ms": strconv.FormatInt(duration.Milliseconds(), 10),
		},
		Text: "DTR hardware reset " + lifecycle,
	})
}

func (runtime *Runtime) beginResetAttempt(
	ctx context.Context,
	closeEpoch uint64,
) (context.Context, chan struct{}, func(), error) {
	runtime.mu.Lock()
	if runtime.closeInProgress || runtime.closeEpoch != closeEpoch {
		runtime.mu.Unlock()
		return nil, nil, nil, errors.New("serial close superseded the reset request")
	}
	if runtime.connectionState == "close_failed" || len(runtime.retainedClose) != 0 {
		reason := runtime.connectionReason
		runtime.paused = true
		runtime.mu.Unlock()
		return nil, nil, nil, fmt.Errorf(
			"previous serial close must be retried before resetting: %s",
			reason,
		)
	}
	resetContext, cancelReset := context.WithCancel(ctx)
	resetDone := make(chan struct{})
	runtime.connecting = true
	runtime.connectCancel = cancelReset
	runtime.connectDone = resetDone
	runtime.mu.Unlock()

	finishReset := func() {
		cancelReset()
		runtime.mu.Lock()
		if runtime.connectDone == resetDone {
			runtime.connecting = false
			runtime.connectCancel = nil
			runtime.connectDone = nil
		}
		runtime.mu.Unlock()
		close(resetDone)
	}
	return resetContext, resetDone, finishReset, nil
}

func (runtime *Runtime) RefreshStatus(ctx context.Context) (native.Status, error) {
	frame, err := runtime.Request(ctx, native.OpGetStatus, nil, native.OpStatus)
	if err != nil {
		return native.Status{}, err
	}
	return native.ParseStatus(frame.Payload)
}

// SetBoardSilent updates only the MCU Silent bit and verifies the resulting
// SETTINGS frame. Callers must invoke it only for an explicit routing policy.
func (runtime *Runtime) SetBoardSilent(ctx context.Context, silent bool) (native.Settings, error) {
	settings, err := querySettings(ctx, runtime)
	if err != nil {
		return native.Settings{}, err
	}
	current := settings.Flags&native.SettingsSilent != 0
	if current == silent {
		return settings, nil
	}
	if silent {
		settings.Flags |= native.SettingsSilent
	} else {
		settings.Flags &^= native.SettingsSilent
	}
	if err := storeSettings(ctx, runtime, settings); err != nil {
		return native.Settings{}, err
	}
	verified, err := querySettings(ctx, runtime)
	if err != nil {
		return native.Settings{}, err
	}
	if (verified.Flags&native.SettingsSilent != 0) != silent {
		return native.Settings{}, errors.New("board silent-state readback did not match requested state")
	}
	return verified, nil
}

func (runtime *Runtime) currentSession() *link.Session {
	runtime.mu.RLock()
	defer runtime.mu.RUnlock()
	return runtime.session
}

func (runtime *Runtime) discoveryOptions(options Options) link.DiscoveryOptions {
	runtime.mu.RLock()
	allowPortRebind := runtime.connectionState == "reconnecting" &&
		runtime.session == nil && runtime.portRebindAllowed && runtime.port.IsUSB
	lastPort := runtime.port
	runtime.mu.RUnlock()
	filter := options.Filter
	if allowPortRebind {
		filter.Preferred = mergeObservedDeviceIdentity(filter.Preferred, lastPort)
	}
	return link.DiscoveryOptions{
		Filter: filter, BaudRate: options.BaudRate,
		StartupWait: options.StartupWait, RequestTimeout: options.RequestTimeout,
		HelloAttempts:     options.HelloAttempts,
		ResetAfterOpen:    runtime.resetAfterOpen,
		AllowPortRebind:   allowPortRebind,
		CandidateSelected: runtime.observeConnectionCandidate,
	}
}

func (runtime *Runtime) observeConnectionCandidate(candidate ports.Info) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if !runtime.connecting || runtime.session != nil {
		return
	}
	runtime.connectionCandidate = candidate
	runtime.publishEvent(runtime.connectionProgressEventLocked("attempting"))
}

func mergeObservedDeviceIdentity(
	preferred ports.Identity,
	observed ports.Info,
) ports.Identity {
	if value := strings.TrimSpace(observed.Name); value != "" {
		preferred.Port = value
	}
	if value := strings.TrimSpace(observed.VID); value != "" {
		preferred.VID = value
	}
	if value := strings.TrimSpace(observed.PID); value != "" {
		preferred.PID = value
	}
	if value := strings.TrimSpace(observed.SerialNumber); value != "" {
		preferred.SerialNumber = value
	}
	if value := strings.TrimSpace(observed.InstanceID); value != "" {
		preferred.InstanceID = value
	}
	for _, value := range []string{
		observed.FriendlyName,
		observed.Product,
		observed.Manufacturer,
	} {
		if value = strings.TrimSpace(value); value != "" {
			preferred.Name = value
			break
		}
	}
	return preferred
}

// resetAfterOpen consumes the reconnect reset permit before pulsing. Failed
// authentication and subsequent HELLO retries therefore cannot create a reset
// storm. TCP transports never call this hook.
func (runtime *Runtime) resetAfterOpen(_ ports.Info) bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.connectionState != "reconnecting" ||
		!runtime.options.ResetOnReconnect ||
		runtime.resetIssued {
		return false
	}
	runtime.resetIssued = true
	return true
}

func (runtime *Runtime) attach(result link.OpenResult) bool {
	return runtime.attachWhen(result, nil)
}

// attachWhen atomically validates an optional connection-attempt predicate and
// claims its authenticated session. The predicate runs while runtime.mu is
// held so Close cannot pause the runtime between validation and attachment.
func (runtime *Runtime) attachWhen(result link.OpenResult, allowed func() bool) bool {
	runtime.mu.Lock()
	if (allowed != nil && !allowed()) ||
		(runtime.session != nil && runtime.session != result.Session) ||
		len(runtime.retainedClose) != 0 {
		runtime.mu.Unlock()
		return false
	}
	reconnected := runtime.connectionState == "reconnecting"
	runtime.generation++
	generation := runtime.generation
	runtime.session = result.Session
	previousProgramming := runtime.programming
	if runtime.programming.Device.Port != "" && !sameProgrammingDevice(runtime.programming.Device, programmingIdentity(result.Port)) {
		runtime.programming = ProgrammingSnapshot{Revision: previousProgramming.Revision}
	}
	runtime.programming.IntentionalUARTRelease = false
	runtime.programming.Device = programmingIdentity(result.Port)
	runtime.programming.ConnectionGeneration = generation
	runtime.touchProgrammingLocked(previousProgramming)
	runtime.port = result.Port
	runtime.hello = result.Hello
	runtime.status = native.Status{}
	runtime.settings = native.Settings{}
	runtime.boardName = native.BoardName{}
	runtime.haveStatus = false
	runtime.haveSettings = false
	runtime.haveBoardName = false
	runtime.statusUpdated = time.Time{}
	runtime.haveFrontPanel = false
	runtime.haveFrontPanelSegments = false
	runtime.frontPanel = native.FrontPanel{}
	runtime.frontPanelUpdated = time.Time{}
	runtime.statusLED = native.StatusLEDState{}
	runtime.haveStatusLED = false
	runtime.statusLEDUpdated = time.Time{}
	runtime.clearMotionLocked()
	runtime.connectionState = "connected"
	runtime.connectionReason = ""
	runtime.connectionUpdated = time.Now()
	runtime.connectionAttemptStart = time.Time{}
	runtime.connectionNextRetry = time.Time{}
	runtime.connectionRetryDelay = 0
	runtime.connectionCandidate = result.Port
	runtime.reconnectEpoch++
	runtime.hardwareProblemEpoch++
	runtime.resetTransportLossState()
	runtime.portRebindAllowed = false
	observer := runtime.deviceObserver
	ready := runtime.connectionReadyHandler
	runtime.mu.Unlock()
	result.Session.SetBeforeClose(func() {
		runtime.latchActiveUseBeforeTransportClose(result.Session, generation)
	})

	lifecycle := "connect"
	if reconnected {
		lifecycle = "reconnected"
	}
	// Publish the authoritative connected state before callbacks or the pump can
	// observe a rapidly disappearing transport. This prevents an older
	// reconnecting event from landing after the new connected generation.
	runtime.publishConnection(lifecycle, result.Port, "")
	runtime.setHardwareProblems(nil)
	if result.Port.IsUSB {
		runtime.publishUSBConnection("usb.reconnected", lifecycle, result.Port, "", "connected")
	}

	if observer != nil {
		observer(result.Port, result.Hello)
	}
	if ready != nil {
		go ready(result.Port, result.Hello)
	}
	go runtime.pump(result.Session, generation)
	if runtime.emergencyStop.Load() {
		go runtime.reassertEmergencyStop()
	}
	go runtime.syncProgramState(runtime.ProgramState(), "connected")
	go runtime.provisionDefaultStatusProfiles(generation)
	go runtime.programStateHeartbeat(generation)
	go runtime.boardLivenessMonitor(generation)
	return true
}

// provisionDefaultStatusProfiles installs the Go-owned factory table only
// into missing/corrupt EEPROM slots. Existing user profiles are never
// overwritten, and older firmware simply omits the capability.
func (runtime *Runtime) provisionDefaultStatusProfiles(generation uint64) {
	runtime.mu.RLock()
	connected := runtime.session != nil && runtime.generation == generation
	capabilities := runtime.hello.Capabilities
	timeout := runtime.options.RequestTimeout
	runtime.mu.RUnlock()
	if !connected || capabilities&native.CapabilityStatusProfiles == 0 {
		return
	}
	if timeout <= 0 {
		timeout = 1200 * time.Millisecond
	}
	if !runtime.provisionDefaultSettings(generation, timeout) {
		return
	}
	profiles := native.DefaultStatusProfiles(native.FactoryStatusBrightness)
	written := 0
	for condition, factory := range profiles {
		runtime.mu.RLock()
		current := runtime.session != nil && runtime.generation == generation
		runtime.mu.RUnlock()
		if !current {
			return
		}
		payload, _ := native.StatusProfileGetPayload(byte(condition))
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		frame, err := runtime.Request(ctx, native.OpStatusProfileGet, payload, native.OpStatusProfile)
		cancel()
		if err != nil {
			runtime.publishEvent(Event{Kind: "status_led.profile.provision", Lifecycle: "failed", Reason: err.Error(), Text: "factory status profile query failed: " + err.Error()})
			return
		}
		profile, err := native.ParseStatusProfile(frame.Payload)
		if err != nil {
			runtime.publishEvent(Event{Kind: "status_led.profile.provision", Lifecycle: "failed", Reason: err.Error(), Text: "factory status profile response failed validation: " + err.Error()})
			return
		}
		if profile.Persisted {
			continue
		}
		setPayload, err := native.StatusProfileSetPayload(byte(condition), factory)
		if err != nil {
			return
		}
		ctx, cancel = context.WithTimeout(context.Background(), timeout)
		err = runtime.Command(ctx, native.OpStatusProfileSet, setPayload)
		cancel()
		if err != nil {
			runtime.publishEvent(Event{Kind: "status_led.profile.provision", Lifecycle: "failed", Reason: err.Error(), Text: fmt.Sprintf("factory status profile %d write failed: %v", condition, err)})
			return
		}
		written++
	}
	if written != 0 {
		runtime.publishEvent(Event{
			Kind: "status_led.profile.provision", Lifecycle: "complete",
			Text:     fmt.Sprintf("installed %d missing host-owned factory status profiles", written),
			Metadata: map[string]string{"written": strconv.Itoa(written)},
		})
	}
}

func (runtime *Runtime) provisionDefaultSettings(generation uint64, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	frame, err := runtime.Request(ctx, native.OpGetSettings, nil, native.OpSettings)
	cancel()
	if err != nil {
		runtime.publishEvent(Event{Kind: "settings.factory.provision", Lifecycle: "failed", Reason: err.Error(), Text: "factory settings query failed: " + err.Error()})
		return false
	}
	settings, err := native.ParseSettings(frame.Payload)
	if err != nil {
		runtime.publishEvent(Event{Kind: "settings.factory.provision", Lifecycle: "failed", Reason: err.Error(), Text: "factory settings response failed validation: " + err.Error()})
		return false
	}
	if settings.Persisted {
		return true
	}
	runtime.mu.RLock()
	current := runtime.session != nil && runtime.generation == generation
	runtime.mu.RUnlock()
	if !current {
		return false
	}
	factory := native.DefaultSettings()
	payload, err := factory.Payload()
	if err != nil {
		return false
	}
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	err = runtime.Command(ctx, native.OpSetSettings, payload)
	cancel()
	if err != nil {
		runtime.publishEvent(Event{Kind: "settings.factory.provision", Lifecycle: "failed", Reason: err.Error(), Text: "factory settings write failed: " + err.Error()})
		return false
	}
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	frame, err = runtime.Request(ctx, native.OpGetSettings, nil, native.OpSettings)
	cancel()
	if err != nil {
		return false
	}
	confirmed, err := native.ParseSettings(frame.Payload)
	factory.Persisted = true
	if err != nil || !confirmed.Persisted || confirmed != factory {
		reason := "read-back did not match canonical host defaults"
		if err != nil {
			reason = err.Error()
		}
		runtime.publishEvent(Event{Kind: "settings.factory.provision", Lifecycle: "failed", Reason: reason, Text: "factory settings verification failed: " + reason})
		return false
	}
	runtime.publishEvent(Event{Kind: "settings.factory.provision", Lifecycle: "complete", Text: "installed and verified missing host-owned factory settings"})
	return true
}

// BoardName reads the operator name from the CRC-backed settings exchange.
func (runtime *Runtime) BoardName(ctx context.Context) (native.BoardName, error) {
	snapshot := runtime.Snapshot()
	if !snapshot.Connected || snapshot.Hello.Capabilities&native.CapabilityBoardName == 0 {
		return native.BoardName{}, errors.New("connected firmware does not support persistent board names")
	}
	frame, err := runtime.Request(ctx, native.OpGetSettings, nil, native.OpSettings)
	if err != nil {
		return native.BoardName{}, err
	}
	return native.ParseBoardNameFromSettings(frame.Payload)
}

// SetBoardName writes and independently reads back the operator name.
// Empty names deliberately clear the value while retaining a valid record.
func (runtime *Runtime) SetBoardName(ctx context.Context, name string) (native.BoardName, error) {
	if err := native.ValidateBoardName(name); err != nil {
		return native.BoardName{}, err
	}
	snapshot := runtime.Snapshot()
	if !snapshot.Connected || snapshot.Hello.Capabilities&native.CapabilityBoardName == 0 {
		return native.BoardName{}, errors.New("connected firmware does not support persistent board names")
	}
	frame, err := runtime.Request(ctx, native.OpGetSettings, nil, native.OpSettings)
	if err != nil {
		return native.BoardName{}, fmt.Errorf("read settings before board-name write: %w", err)
	}
	settings, err := native.ParseSettings(frame.Payload)
	if err != nil {
		return native.BoardName{}, fmt.Errorf("validate settings before board-name write: %w", err)
	}
	payload, err := native.SettingsWithBoardNamePayload(settings, name)
	if err != nil {
		return native.BoardName{}, err
	}
	if err := runtime.Command(ctx, native.OpSetSettings, payload); err != nil {
		return native.BoardName{}, err
	}
	confirmed, err := runtime.BoardName(ctx)
	if err != nil {
		return native.BoardName{}, fmt.Errorf("read back board name: %w", err)
	}
	if !confirmed.Persisted || confirmed.Name != name {
		return native.BoardName{}, fmt.Errorf("board name readback=%q persisted=%t; wanted %q", confirmed.Name, confirmed.Persisted, name)
	}
	return confirmed, nil
}

// syncProgramState mirrors the latest host-owned semantic state after HELLO
// and after every state change. Serialization prevents stale concurrent state
// changes from becoming the board's final value; older firmware simply omits
// the capability and continues to interoperate.
func (runtime *Runtime) syncProgramState(snapshot ProgramStateSnapshot, lifecycle string) {
	runtime.programStateSyncMu.Lock()
	defer runtime.programStateSyncMu.Unlock()

	current := runtime.ProgramState()
	if current.Revision != snapshot.Revision {
		snapshot = current
	}
	runtime.mu.RLock()
	connected := runtime.session != nil
	capabilities := runtime.hello.Capabilities
	generation := runtime.generation
	timeout := runtime.options.RequestTimeout
	runtime.mu.RUnlock()
	if !connected || capabilities&native.CapabilityProgramState == 0 {
		return
	}
	if lifecycle != "heartbeat" && runtime.programStateSent &&
		runtime.programStateSentGeneration == generation &&
		runtime.programStateSentRevision == snapshot.Revision &&
		runtime.programStateSentMode == snapshot.Mode {
		return
	}
	payload := native.ProgramStatePayload(snapshot.Mode == ProgramRunning)
	if timeout <= 0 {
		timeout = 1200 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	err := runtime.Command(ctx, native.OpProgramState, payload)
	cancel()
	if err != nil {
		var busy *ResourceBusyError
		if errors.As(err, &busy) && busy.Resource == "serial_channel" {
			runtime.publishEvent(Event{Kind: "program.state.sync", Lifecycle: "deferred",
				State: string(snapshot.Mode), Reason: err.Error(), Text: "program state presentation deferred by prepared playback"})
			return
		}
		runtime.publishEvent(Event{
			Kind: "program.state.sync", Lifecycle: "failed",
			State: string(snapshot.Mode), Reason: err.Error(),
			Text: fmt.Sprintf("program state %s sync failed: %v", snapshot.Mode, err),
		})
		return
	}
	runtime.programStateSent = true
	runtime.programStateSentGeneration = generation
	runtime.programStateSentRevision = snapshot.Revision
	runtime.programStateSentMode = snapshot.Mode
	if lifecycle != "heartbeat" {
		runtime.publishEvent(Event{
			Kind: "program.state.sync", Lifecycle: lifecycle,
			State: string(snapshot.Mode),
			Text:  fmt.Sprintf("program state %s sent to board", snapshot.Mode),
		})
	}
}

// programStateHeartbeat keeps firmware's host-presence watchdog truthful even
// when no telemetry consumer is subscribed. It sends no status query and ends
// automatically when this authenticated connection generation changes.
func (runtime *Runtime) programStateHeartbeat(generation uint64) {
	ticker := time.NewTicker(programStateHeartbeatPeriod)
	defer ticker.Stop()
	for range ticker.C {
		runtime.mu.RLock()
		active := runtime.generation == generation && runtime.session != nil
		runtime.mu.RUnlock()
		if !active {
			return
		}
		runtime.syncProgramState(runtime.ProgramState(), "heartbeat")
	}
}

// boardLivenessMonitor proves that an authenticated application session is
// still answering requests. A writable COM handle is not sufficient evidence:
// a wedged MCU can leave the USB-UART adapter and OS handle alive indefinitely.
// Three bounded failures trigger one DTR pulse followed by normal identity-
// based reconnect; the replacement connection generation owns the next probe.
func (runtime *Runtime) boardLivenessMonitor(generation uint64) {
	ticker := time.NewTicker(boardLivenessProbePeriod)
	defer ticker.Stop()
	tracker := boardLivenessFailureTracker{}
	for range ticker.C {
		runtime.mu.RLock()
		active := runtime.generation == generation && runtime.session != nil && !runtime.paused
		timeout := runtime.options.RequestTimeout
		runtime.mu.RUnlock()
		if !active {
			return
		}
		if timeout <= 0 {
			timeout = 1200 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		_, err := runtime.RefreshStatus(ctx)
		cancel()

		runtime.mu.RLock()
		stillActive := runtime.generation == generation && runtime.session != nil && !runtime.paused
		runtime.mu.RUnlock()
		if !stillActive {
			return
		}
		if !tracker.observe(err) {
			continue
		}

		runtime.publishEvent(Event{
			Kind: "board.liveness", Lifecycle: "dtr_recovery", State: "unresponsive",
			Reason: err.Error(),
			Text:   fmt.Sprintf("board missed %d authenticated status probes; pulsing DTR once", boardLivenessFailureLimit),
			Metadata: map[string]string{
				"generation": strconv.FormatUint(generation, 10),
				"failures":   strconv.Itoa(boardLivenessFailureLimit),
			},
		})

		recoveryContext, cancelRecovery := context.WithTimeout(context.Background(), timeout+5*time.Second)
		pulseErr := runtime.PulseResetFor(recoveryContext, 120*time.Millisecond)
		cancelRecovery()
		reconnectContext, cancelReconnect := context.WithTimeout(context.Background(), 10*time.Second)
		reconnectErr := runtime.Reconnect(reconnectContext, "board liveness recovery after consecutive status timeouts")
		cancelReconnect()
		if pulseErr != nil || reconnectErr != nil {
			runtime.publishEvent(Event{
				Kind: "board.liveness", Lifecycle: "recovery_failed", State: "unresponsive",
				Reason: errors.Join(pulseErr, reconnectErr).Error(),
				Text:   "board DTR recovery did not complete; automatic reconnect remains armed",
			})
		}
		return
	}
}

type boardLivenessFailureTracker struct {
	failures uint8
}

func (tracker *boardLivenessFailureTracker) observe(err error) bool {
	var busy *ResourceBusyError
	if errors.As(err, &busy) && busy.Resource == "serial_channel" && busy.Owner == "media_timeline" {
		// No probe went on the wire. Neither diagnose a lost board nor invent
		// a successful liveness response from intentional admission deferral.
		return false
	}
	if err == nil {
		tracker.failures = 0
		return false
	}
	if tracker.failures < boardLivenessFailureLimit {
		tracker.failures++
	}
	return tracker.failures >= boardLivenessFailureLimit
}

func (runtime *Runtime) detach(pause bool) error {
	reason := "connection replaced"
	if pause {
		reason = "closed by host"
	}
	return runtime.detachReason(pause, reason)
}

func (runtime *Runtime) detachReason(pause bool, reason string) error {
	runtime.detachMu.Lock()
	defer runtime.detachMu.Unlock()

	runtime.mu.RLock()
	attached := runtime.session != nil
	beforeDisconnect := runtime.beforeDisconnect
	runtime.mu.RUnlock()
	if attached && beforeDisconnect != nil {
		beforeDisconnect(reason)
	}
	if attached && runtime.lcdPresenter != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
		_ = runtime.lcdPresenter.PrepareDisconnect(ctx)
		cancel()
	}
	runtime.mu.Lock()
	session := runtime.session
	port := runtime.port
	runtime.paused = pause
	previousProgramming := runtime.programming
	runtime.programming.IntentionalUARTRelease = pause && runtime.programming.Active && runtime.programming.RestorationPending
	runtime.touchProgrammingLocked(previousProgramming)
	runtime.reconnectEpoch++
	runtime.portRebindAllowed = false
	runtime.connectionAttemptStart = time.Time{}
	runtime.connectionNextRetry = time.Time{}
	runtime.connectionRetryDelay = 0
	runtime.connectionCandidate = port
	if session != nil {
		// Invalidate the pump before asking the transport to close, but retain
		// the session as the exclusive owner until Close confirms the OS handle
		// is gone. A retryable CancelIoEx failure must never permit another open.
		runtime.generation++
		runtime.connectionState = "closing"
		runtime.connectionReason = reason
		runtime.connectionUpdated = time.Now()
	}
	runtime.mu.Unlock()
	if session == nil {
		runtime.mu.Lock()
		runtime.clearPeerStateLocked()
		runtime.connectionState = "disconnected"
		runtime.connectionReason = reason
		runtime.connectionUpdated = time.Now()
		runtime.mu.Unlock()
		return nil
	}

	if err := session.Close(); err != nil {
		runtime.mu.Lock()
		if runtime.session == session {
			runtime.paused = true
			runtime.connectionState = "close_failed"
			runtime.connectionReason = fmt.Sprintf("%s: %v", reason, err)
			runtime.connectionUpdated = time.Now()
		}
		runtime.mu.Unlock()
		return err
	}

	runtime.mu.Lock()
	if runtime.session != session {
		runtime.mu.Unlock()
		return errors.New("serial session ownership changed while closing")
	}
	runtime.session = nil
	runtime.clearPeerStateLocked()
	runtime.connectionState = "disconnected"
	runtime.connectionReason = reason
	runtime.connectionUpdated = time.Now()
	runtime.mu.Unlock()
	runtime.publishConnection("disconnect", port, reason)
	if port.IsUSB {
		runtime.publishUSBConnection("usb.disconnected", "disconnect", port, reason, "disconnected")
	}
	return nil
}

func buzzerEventMetadata(state native.BuzzerState, generation uint64) map[string]string {
	metadata := map[string]string{
		"frequency_hz":          strconv.Itoa(int(state.FrequencyHz)),
		"duration_ms":           strconv.Itoa(int(state.DurationMS)),
		"muted":                 strconv.FormatBool(state.Muted),
		"connection_generation": strconv.FormatUint(generation, 10),
	}
	if state.Timed {
		metadata["device_micros"] = strconv.FormatUint(uint64(state.DeviceMicros), 10)
	}
	return metadata
}

func (runtime *Runtime) pump(session *link.Session, generation uint64) {
	disconnectReason := "transport closed"
	terminalErrorPublished := false
	for {
		select {
		case event := <-session.Events():
			if event.Err != nil {
				if event.Recoverable {
					runtime.publishRecoveredFrameAnomaly(event.Err)
					continue
				}
				disconnectReason = event.Err.Error()
				runtime.publish("error", event.Err.Error(), native.Frame{})
				terminalErrorPublished = true
				if event.CloseFailure {
					runtime.mu.Lock()
					if runtime.generation == generation && runtime.session == session {
						runtime.generation++
						runtime.reconnectEpoch++
						runtime.paused = true
						runtime.connectionState = "close_failed"
						runtime.connectionReason = disconnectReason
						runtime.connectionUpdated = time.Now()
						runtime.portRebindAllowed = false
					}
					runtime.mu.Unlock()
					return
				}
			} else {
				statusLEDRevision, current := runtime.observeAtGeneration(event.Frame, generation)
				if !current {
					continue
				}
				kind := "rx"
				text := fmt.Sprintf(
					"%s seq=%d payload=% X",
					native.OpcodeName(event.Frame.Opcode),
					event.Frame.Seq,
					event.Frame.Payload,
				)
				var parsedDevice *native.DeviceEvent
				var parsedSegments *native.SegmentState
				var parsedBuzzer *native.BuzzerState
				var parsedStatusLED *native.StatusLEDState
				var rfMappingRequired bool
				var rfCaptured uint32
				var hostMenuRequest *native.HostMenuContentRequest
				var hostMenuState *native.HostMenuState
				if event.Frame.Opcode == native.OpStatus {
					kind = "telemetry"
					text = "live status updated"
				} else if event.Frame.Opcode == native.OpHelloResp {
					kind = "identity"
					text = "application HELLO received"
					// Identity bytes include fixed-width build metadata and are
					// useful only to a protocol debugger. Ordinary UI/IPC events
					// deliberately omit the raw HELLO payload.
					event.Frame.Payload = nil
				} else if event.Frame.Opcode == native.OpFrontPanel {
					kind = "front_panel.changed"
					text = "front-panel state changed"
				} else if event.Frame.Opcode == native.OpEvent {
					if parsed, err := native.ParseDeviceEvent(event.Frame.Payload); err == nil {
						rfMappingRequired, rfCaptured = runtime.observeRFLearningEvent(parsed)
						kind, text = describeDeviceEvent(parsed)
						parsedDevice = &parsed
					} else {
						kind = "error"
						text = err.Error()
					}
				} else if event.Frame.Opcode == native.OpSegmentChanged {
					if state, err := native.ParseSegmentState(event.Frame.Payload); err == nil {
						kind = "front_panel.segment"
						text = "seven-segment display changed"
						parsedSegments = &state
					} else {
						kind, text = "error", err.Error()
					}
				} else if event.Frame.Opcode == native.OpBuzzerChanged {
					if state, err := native.ParseBuzzerState(event.Frame.Payload); err == nil {
						kind = "buzzer.note"
						text = fmt.Sprintf("buzzer note %d Hz for %d ms", state.FrequencyHz, state.DurationMS)
						parsedBuzzer = &state
					} else {
						kind, text = "error", err.Error()
					}
				} else if event.Frame.Opcode == native.OpStatusLEDChanged {
					if state, err := native.ParseStatusLEDState(event.Frame.Payload); err == nil {
						if statusLEDRevision == 0 {
							// Repeated compositor frames carry no new state. Keep the
							// snapshot watermark stable and do not amplify them over IPC.
							continue
						}
						if !runtime.shouldPublishStatusLED(state, time.Now()) {
							// The snapshot above still observes every firmware frame. Only
							// host presentation events are bounded so a 50/60 FPS physical
							// animation cannot force every client to serialize and repaint.
							continue
						}
						kind = "status_led.changed"
						text = fmt.Sprintf("status LED changed to #%02X%02X%02X", state.Red, state.Green, state.Blue)
						parsedStatusLED = &state
					} else {
						kind, text = "error", err.Error()
					}
				} else if event.Frame.Opcode == native.OpHostMenuRequest {
					if request, err := native.ParseHostMenuContentRequest(event.Frame.Payload); err == nil {
						kind = "menu.content.request"
						text = fmt.Sprintf("host-menu content requested node=0x%02X generation=%d reason=%d attempt=%d", request.ID, request.Generation, request.Reason, request.Attempt)
						hostMenuRequest = &request
					} else {
						kind, text = "error", err.Error()
					}
				} else if event.Frame.Opcode == native.OpHostMenuState {
					if state, err := native.ParseHostMenuState(event.Frame.Payload); err == nil {
						kind = "menu.content.applied"
						text = fmt.Sprintf("host-menu board state node=0x%02X generation=%d phase=%d attempt=%d revision=%d", state.ActiveID, state.Generation, state.Phase, state.Attempt, state.Revision)
						hostMenuState = &state
					} else {
						kind, text = "error", err.Error()
					}
				}
				if hostMenuRequest != nil {
					runtime.publishEvent(Event{
						Kind: kind, Text: text, Frame: event.Frame,
						Source: "board", Target: "host", MessageType: "request",
						Metadata: map[string]string{
							"generation": strconv.Itoa(int(hostMenuRequest.Generation)),
							"node_id":    fmt.Sprintf("0x%02X", hostMenuRequest.ID),
							"reason":     strconv.Itoa(int(hostMenuRequest.Reason)),
							"attempt":    strconv.Itoa(int(hostMenuRequest.Attempt)),
						},
					})
				} else if hostMenuState != nil {
					runtime.publishEvent(Event{
						Kind: kind, Text: text, Frame: event.Frame,
						Source: "board", Target: "host", MessageType: "reaction",
						Metadata: map[string]string{
							"generation": strconv.Itoa(int(hostMenuState.Generation)),
							"node_id":    fmt.Sprintf("0x%02X", hostMenuState.ActiveID),
							"phase":      strconv.Itoa(int(hostMenuState.Phase)),
							"attempt":    strconv.Itoa(int(hostMenuState.Attempt)),
							"revision":   strconv.Itoa(int(hostMenuState.Revision)),
						},
					})
				} else if parsedSegments != nil {
					runtime.publishEvent(Event{
						Kind: kind, Text: text, Frame: event.Frame,
						Source: "board", Target: "host", MessageType: "event",
						Metadata: map[string]string{
							"raw_segments": fmt.Sprintf("%02X%02X%02X%02X", parsedSegments.RawSegments[0], parsedSegments.RawSegments[1], parsedSegments.RawSegments[2], parsedSegments.RawSegments[3]),
							"brightness":   strconv.Itoa(int(parsedSegments.Brightness)),
						},
					})
				} else if parsedBuzzer != nil {
					runtime.publishEvent(Event{
						Kind: kind, Text: text, Frame: event.Frame,
						Source: "board", Target: "host", MessageType: "event",
						Metadata: buzzerEventMetadata(*parsedBuzzer, generation),
					})
				} else if parsedStatusLED != nil {
					runtime.publishEvent(Event{
						Kind: kind, Text: text, Frame: event.Frame,
						Source: "board", Target: "host", MessageType: "event",
						Metadata: map[string]string{
							"red":                   strconv.Itoa(int(parsedStatusLED.Red)),
							"green":                 strconv.Itoa(int(parsedStatusLED.Green)),
							"blue":                  strconv.Itoa(int(parsedStatusLED.Blue)),
							"hex":                   fmt.Sprintf("#%02X%02X%02X", parsedStatusLED.Red, parsedStatusLED.Green, parsedStatusLED.Blue),
							"brightness":            strconv.Itoa(int(parsedStatusLED.Brightness)),
							"effect":                strconv.Itoa(int(parsedStatusLED.Effect)),
							"condition":             strconv.Itoa(int(parsedStatusLED.Condition)),
							"revision":              strconv.FormatUint(statusLEDRevision, 10),
							"connection_generation": strconv.FormatUint(generation, 10),
						},
					})
				} else if parsedDevice != nil {
					if parsedDevice.Type == native.EventRelay {
						runtime.publishCommandEvidence(CommandEvidence{RelayEdge: true, RelayMask: parsedDevice.RelayMask, DeviceMicros: parsedDevice.DeviceMicros, Timed: parsedDevice.Timed, ObservedAt: time.Now()})
					}
					deviceEvent := Event{
						Kind: kind, Text: text, Frame: event.Frame,
						Source: "board", Target: "host", MessageType: "event",
					}
					if parsedDevice.Type == native.EventRFReceived {
						deviceEvent.RFCode, deviceEvent.RFBits = parsedDevice.RFCode, parsedDevice.RFBits
						deviceEvent.RFProtocol, deviceEvent.RFPulseUS = parsedDevice.RFProtocol, parsedDevice.RFPulseUS
						deviceEvent.RFID, deviceEvent.HaveRFID = parsedDevice.RFLearnedID, parsedDevice.RFLearnedID != 0xFF
						if parsedDevice.Timed {
							deviceEvent.Metadata = map[string]string{"device_micros": strconv.FormatUint(uint64(parsedDevice.DeviceMicros), 10)}
						}
						if deviceEvent.Metadata == nil {
							deviceEvent.Metadata = make(map[string]string)
						}
						deviceEvent.Metadata["connection_generation"] = strconv.FormatUint(generation, 10)
					}
					if parsedDevice.Type == native.EventAppNavigation {
						deviceEvent.Target = "app.clients"
						deviceEvent.Action = "navigate"
						deviceEvent.Metadata = map[string]string{
							"page": parsedDevice.AppPage, "value": parsedDevice.AppPage,
							"target_instance": parsedDevice.AppTarget,
						}
					}
					runtime.publishEvent(deviceEvent)
				} else {
					if event.Frame.Opcode == native.OpACK && !event.ReceivedAt.IsZero() {
						runtime.publishEvent(Event{Kind: kind, Text: text, Frame: event.Frame, Source: "board", Target: "host", Metadata: map[string]string{
							"transport_received_at": event.ReceivedAt.Format(time.RFC3339Nano),
							"observer_delay_ms":     fmt.Sprintf("%.3f", time.Since(event.ReceivedAt).Seconds()*1000),
						}})
					} else {
						runtime.publish(kind, text, event.Frame)
					}
				}
				if rfMappingRequired && parsedDevice != nil {
					runtime.publishRFMappingRequired(*parsedDevice, rfCaptured)
					captureSession := runtime.RFLearnState().StartedAt
					go runtime.stopAfterRFLearnCapture(generation, rfCaptured, captureSession)
				}
				if parsedDevice != nil &&
					parsedDevice.Type == native.EventRFReceived {
					runtime.observeRFGesture(*parsedDevice)
				}
				if parsedDevice != nil && parsedDevice.Type == native.EventAutomation {
					runtime.dispatchBoardAutomation(*parsedDevice)
				}
				if hostMenuRequest != nil {
					runtime.dispatchHostMenuRequest(*hostMenuRequest)
				}
			}
		case <-session.Done():
			if terminalErr := session.TerminalError(); terminalErr != nil {
				disconnectReason = terminalErr.Error()
				if !terminalErrorPublished {
					runtime.publish("error", terminalErr.Error(), native.Frame{})
				}
			}
			activeAtTransportLoss := runtime.activeUseAtTransportLoss()
			runtime.mu.Lock()
			owned := false
			var port ports.Info
			var epoch uint64
			if runtime.generation == generation && runtime.session == session {
				owned = true
				port = runtime.port
				runtime.session = nil
				previousProgramming := runtime.programming
				runtime.programming.IntentionalUARTRelease = false
				runtime.touchProgrammingLocked(previousProgramming)
				runtime.clearPeerStateLocked()
				runtime.connectionState = "reconnecting"
				runtime.connectionReason = disconnectReason
				runtime.connectionUpdated = time.Now()
				runtime.connectionAttemptStart = time.Time{}
				runtime.connectionNextRetry = time.Time{}
				runtime.connectionRetryDelay = 0
				runtime.connectionCandidate = port
				runtime.reconnectEpoch++
				epoch = runtime.reconnectEpoch
				runtime.resetIssued = false
				runtime.portRebindAllowed = port.IsUSB
			}
			runtime.mu.Unlock()
			if owned {
				go runtime.refreshHardwareProblems(activeAtTransportLoss)
				runtime.markRFLearningDisconnected("device disconnected")
				if port.IsUSB {
					runtime.publishUSBConnection(
						"usb.disconnected", "disconnect", port,
						disconnectReason, "disconnected",
					)
				}
				// The runtime transitions directly to reconnecting. Publishing a
				// transient generic disconnected state made TUI/Web clients flicker
				// even though automatic recovery was already active.
				runtime.publishConnection("reconnecting", port, disconnectReason)
				go runtime.autoReconnect(epoch)
			}
			return
		}
	}
}

const statusLEDPresentationInterval = 50 * time.Millisecond

func (runtime *Runtime) shouldPublishStatusLED(state native.StatusLEDState, observedAt time.Time) bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()

	immediate := !runtime.haveStatusLEDPublished ||
		state.Effect != runtime.statusLEDPublished.Effect ||
		state.Condition != runtime.statusLEDPublished.Condition ||
		statusLEDColorDistance(state, runtime.statusLEDPublished) >= 64
	if !immediate && observedAt.Sub(runtime.statusLEDPublishedAt) < statusLEDPresentationInterval {
		runtime.scheduleStatusLEDFlushLocked()
		return false
	}
	runtime.statusLEDPublished = state
	runtime.haveStatusLEDPublished = true
	runtime.statusLEDPublishedAt = observedAt
	return true
}

func statusLEDColorDistance(left, right native.StatusLEDState) int {
	distance := 0
	for _, pair := range [][2]byte{{left.Red, right.Red}, {left.Green, right.Green}, {left.Blue, right.Blue}, {left.Brightness, right.Brightness}} {
		delta := int(pair[0]) - int(pair[1])
		if delta < 0 {
			delta = -delta
		}
		if delta > distance {
			distance = delta
		}
	}
	return distance
}

func (runtime *Runtime) publishRecoveredFrameAnomaly(err error) {
	runtime.publishEvent(Event{
		Kind:        "transport.frame.recovered",
		Text:        "discarded an invalid serial frame and resynchronized at its delimiter",
		Source:      "board",
		Target:      "host",
		MessageType: "event",
		Metadata: map[string]string{
			"error":       err.Error(),
			"recoverable": "true",
			"transport":   "serial",
		},
	})
}

func (runtime *Runtime) autoReconnect(epoch uint64) {
	watchContext, stopWatching := context.WithCancel(context.Background())
	defer stopWatching()
	changes, watchErr := ports.WatchChanges(watchContext)
	if watchErr != nil {
		runtime.publish(
			"error",
			"serial device notifications unavailable; using bounded retry: "+
				watchErr.Error(),
			native.Frame{},
		)
	}
	activityCheck := time.NewTicker(500 * time.Millisecond)
	defer activityCheck.Stop()
	retryTimer := time.NewTimer(time.Hour)
	if !retryTimer.Stop() {
		<-retryTimer.C
	}
	defer retryTimer.Stop()
	var retry <-chan time.Time
	delay := time.Duration(0)
	attempt := true
	for {
		runtime.mu.RLock()
		active := runtime.reconnectEpoch == epoch &&
			runtime.connectionState == "reconnecting" &&
			!runtime.paused &&
			runtime.session == nil
		options := runtime.options
		runtime.mu.RUnlock()
		if !active {
			return
		}

		if attempt {
			attempt = false
			timeout := options.StartupWait +
				time.Duration(options.HelloAttempts)*options.RequestTimeout +
				2*time.Second
			if timeout < 3*time.Second {
				timeout = 3 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			err := runtime.EnsureConnected(ctx)
			cancel()
			if err == nil && runtime.Snapshot().Connected {
				return
			}
			delay = nextReconnectDelay(
				delay,
				options.ReconnectInitialDelay,
				options.ReconnectMaximumDelay,
			)
			if err != nil {
				runtime.publishReconnectFailure(epoch, err.Error(), delay)
			}
			retryTimer.Reset(delay)
			retry = retryTimer.C
		}

		select {
		case _, ok := <-changes:
			if !ok {
				changes = nil
			}
			if retry != nil && !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retry = nil
			delay = 0
			attempt = true
		case <-activityCheck.C:
			// Re-check epoch/pause state without periodically enumerating.
		case <-retry:
			retry = nil
			attempt = true
		}
	}
}

func nextReconnectDelay(current, initial, maximum time.Duration) time.Duration {
	if initial <= 0 {
		initial = defaultReconnectInitialDelay
	}
	if maximum <= 0 {
		maximum = defaultReconnectMaximumDelay
	}
	if maximum < initial {
		maximum = initial
	}
	if current < initial {
		return initial
	}
	if current >= maximum || current > maximum/2 {
		return maximum
	}
	next := current * 2
	if next > maximum {
		return maximum
	}
	return next
}

// publishReconnectFailure updates and emits one failure only while its epoch
// still owns the reconnecting state. Keeping the runtime lock through event
// publication prevents a stale failure from landing after a successful attach.
func (runtime *Runtime) publishReconnectFailure(
	epoch uint64,
	reason string,
	delay time.Duration,
) bool {
	runtime.mu.Lock()
	if runtime.reconnectEpoch != epoch ||
		runtime.connectionState != "reconnecting" ||
		runtime.paused || runtime.session != nil {
		runtime.mu.Unlock()
		return false
	}
	runtime.connectionReason = reason
	runtime.connectionUpdated = time.Now()
	runtime.connectionRetryDelay = delay
	runtime.connectionNextRetry = runtime.connectionUpdated.Add(delay)
	port := runtime.connectionCandidate
	if port.Name == "" {
		port = runtime.port
	}
	progress := runtime.connectionProgressEventLocked("waiting_retry")
	runtime.publishConnection("reconnecting", port, reason)
	runtime.publishEvent(progress)
	runtime.mu.Unlock()
	return true
}

func (runtime *Runtime) observe(frame native.Frame) uint64 {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return runtime.observeLocked(frame)
}

func (runtime *Runtime) observeAtGeneration(frame native.Frame, generation uint64) (uint64, bool) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.generation != generation || runtime.session == nil {
		return 0, false
	}
	return runtime.observeLocked(frame), true
}

func (runtime *Runtime) observeLocked(frame native.Frame) uint64 {
	switch frame.Opcode {
	case native.OpPWMValues:
		if values, err := native.ParsePWMValues(frame.Payload); err == nil {
			runtime.publishPWMValuesLocked(values)
		}
	case native.OpStatus:
		if status, err := native.ParseStatus(frame.Payload); err == nil {
			now := time.Now()
			runtime.status = status
			runtime.haveStatus = true
			runtime.statusUpdated = now
			runtime.reconcileMotionLocked(status.ActiveRelays, now)
			runtime.recordStatus(now, status)
		}
	case native.OpSettings:
		if settings, err := native.ParseSettings(frame.Payload); err == nil {
			runtime.settings = settings
			runtime.haveSettings = true
			runtime.observeProgrammingSettingsLocked(settings)
		}
		if name, err := native.ParseBoardNameFromSettings(frame.Payload); err == nil {
			runtime.boardName = name
			runtime.haveBoardName = true
		} else {
			runtime.boardName = native.BoardName{}
			runtime.haveBoardName = false
		}
	case native.OpFrontPanel:
		if panel, err := native.ParseFrontPanel(frame.Payload); err == nil {
			runtime.frontPanel = panel
			runtime.haveFrontPanel = true
			runtime.haveFrontPanelSegments = true
			runtime.frontPanelUpdated = time.Now()
		}
	case native.OpSegmentChanged:
		if state, err := native.ParseSegmentState(frame.Payload); err == nil {
			runtime.frontPanel.RawSegments = state.RawSegments
			runtime.frontPanel.Brightness = state.Brightness
			runtime.frontPanel.SegmentsActive = true
			if state.TM1637DetectionKnown {
				runtime.frontPanel.TM1637Detected = state.TM1637Detected
				runtime.frontPanel.TM1637DetectionKnown = true
			}
			runtime.haveFrontPanelSegments = true
			runtime.frontPanelUpdated = time.Now()
		}
	case native.OpStatusLEDChanged:
		if state, err := native.ParseStatusLEDState(frame.Payload); err == nil {
			if runtime.haveStatusLED && runtime.statusLED == state {
				return 0
			}
			runtime.statusLED = state
			runtime.haveStatusLED = true
			runtime.statusLEDUpdated = time.Now()
			runtime.statusLEDRevision++
			return runtime.statusLEDRevision
		}
	case native.OpEvent:
		if event, err := native.ParseDeviceEvent(frame.Payload); err == nil {
			switch event.Type {
			case native.EventDoor:
				runtime.status.DoorOpen = event.DoorOpen
				runtime.statusUpdated = time.Now()
			case native.EventBluetooth:
				runtime.status.BluetoothState = event.Bluetooth
				runtime.statusUpdated = time.Now()
			case native.EventPWMChannel:
				runtime.status.PWMChannel = event.PWMChannel
				runtime.statusUpdated = time.Now()
			case native.EventReset:
				runtime.status.ResetCause = event.ResetCause
				runtime.status.ResetCount = event.ResetCount
				runtime.statusUpdated = time.Now()
			case native.EventRelay:
				runtime.status.ActiveRelays = event.RelayMask
				now := time.Now()
				runtime.statusUpdated = now
				runtime.reconcileMotionLocked(event.RelayMask, now)
			case native.EventAlert:
				if event.AlertKind == native.AlertHot {
					runtime.status.Hot = event.AlertActive
					runtime.statusUpdated = time.Now()
				}
			}
		}
	}
	return 0
}

func describeDeviceEvent(event native.DeviceEvent) (string, string) {
	switch event.Type {
	case native.EventKey:
		gesture := NormalizeGesture(event.Gesture)
		if gesture == "" {
			gesture = fmt.Sprintf("gesture-%d", event.Gesture)
		}
		source := inputSourceName(event.Source)
		if source == "" {
			source = fmt.Sprintf("source-%d", event.Source)
		}
		if event.SourceID != 0xFF {
			return "key", fmt.Sprintf(
				"key %d %s source=%s id=%d",
				event.Key+1,
				gesture,
				source,
				event.SourceID,
			)
		}
		return "key", fmt.Sprintf(
			"key %d %s source=%s",
			event.Key+1,
			gesture,
			source,
		)
	case native.EventDoor:
		if event.DoorOpen {
			return "door", "door opened"
		}
		return "door", "door closed"
	case native.EventBluetooth:
		return "bluetooth", fmt.Sprintf("Bluetooth indicator state %d", event.Bluetooth)
	case native.EventPWMChannel:
		return "pwm", fmt.Sprintf("automatic PWM channel changed to %d", event.PWMChannel)
	case native.EventRFLearned:
		return "rf.learn.capture", fmt.Sprintf("RF learned entry %d; mapping=unmapped", event.RFID)
	case native.EventMacro:
		if event.Macro != nil {
			state := map[byte]string{
				native.MacroIdle:      "idle",
				native.MacroBuffering: "buffering",
				native.MacroPlaying:   "playing",
				native.MacroCancelled: "cancelled",
				native.MacroCompleted: "completed",
				native.MacroFailed:    "failed",
			}[event.Macro.State]
			if state == "" {
				state = fmt.Sprintf("state-%d", event.Macro.State)
			}
			return "macro", fmt.Sprintf(
				"macro %d %s steps=%d/%d buffer=%dB underruns=%d errors=%d",
				event.Macro.ID, state, event.Macro.ExecutedSteps,
				event.Macro.TotalSteps, event.Macro.Fill,
				event.Macro.Underruns, event.Macro.DispatchErrors,
			)
		}
		state := map[byte]string{
			native.MacroEventStarted:   "started",
			native.MacroEventStep:      "advanced",
			native.MacroEventCancelled: "cancelled",
			native.MacroEventCompleted: "completed",
		}[event.MacroState]
		if state == "" {
			state = fmt.Sprintf("state-%d", event.MacroState)
		}
		return "macro", fmt.Sprintf("macro %d %s", event.MacroID, state)
	case native.EventReset:
		return "reset", fmt.Sprintf(
			"controller boot/reset cause=0x%02X count=%d",
			event.ResetCause,
			event.ResetCount,
		)
	case native.EventRFReceived:
		learned := "unlearned"
		if event.RFLearnedID != 0xFF {
			learned = fmt.Sprintf("learned-id=%d", event.RFLearnedID)
		}
		return "rf.receive", fmt.Sprintf(
			"RF received code=%d bits=%d protocol=%d pulse=%dus %s",
			event.RFCode,
			event.RFBits,
			event.RFProtocol,
			event.RFPulseUS,
			learned,
		)
	case native.EventRFLearning:
		state, kind := "unknown", "rf.learn"
		switch event.RFLearnState {
		case native.RFLearningEnded:
			state, kind = "ended", "rf.learn.ended"
		case native.RFLearningCancelled:
			state, kind = "cancelled", "rf.learn.cancelled"
		case native.RFLearningFull:
			state, kind = "storage full", "rf.learn.full"
		case native.RFLearningStarted:
			state, kind = "started", "rf.learn.started"
		case native.RFLearningProgress:
			state, kind = "progress", "rf.learn.progress"
		}
		mode := "indefinite"
		if event.RFLearnMode == native.RFLearnModeTimer {
			mode = "timer"
		}
		return kind, fmt.Sprintf(
			"RF learning %s mode=%s stored=%d configured=%ds remaining=%ds",
			state, mode, event.RFLearnCount,
			event.RFLearnTotalSeconds, event.RFLearnRemainingSeconds,
		)
	case native.EventRelay:
		return "relay", fmt.Sprintf(
			"relay outputs changed; active mask=0x%02X",
			event.RelayMask,
		)
	case native.EventAlert:
		state := "cleared"
		if event.AlertActive {
			state = "active"
		}
		if event.AlertKind == native.AlertHot {
			return "hot", "temperature alert " + state
		}
		return "fault", "firmware fault " + state
	case native.EventAppNavigation:
		return "app.page", fmt.Sprintf(
			"board requested page %s for %s",
			event.AppPage,
			event.AppTarget,
		)
	case native.EventAutomation:
		state := map[byte]string{
			native.AutomationExecuted:           "executed",
			native.AutomationRejected:           "rejected",
			native.AutomationHostMacroRequested: "host-macro-requested",
		}[event.AutomationState]
		return "board.automation", fmt.Sprintf(
			"board automation %d %s action=%d target=%d",
			event.AutomationRecordID, state,
			event.AutomationActionKind, event.AutomationActionTarget,
		)
	default:
		return "event", fmt.Sprintf("device event %d payload=% X", event.Type, event.Raw)
	}
}

func (runtime *Runtime) dispatchBoardAutomation(event native.DeviceEvent) {
	if event.AutomationState != native.AutomationHostMacroRequested ||
		event.AutomationActionKind != native.AutomationActionHostMacroRequest {
		return
	}
	runner := runtime.MacroRunner()
	if runner == nil {
		runtime.PublishHostEvent("board.automation.error", "host macro runner is unavailable")
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := runner.Start(ctx, strconv.Itoa(int(event.AutomationActionTarget))); err != nil {
			runtime.PublishHostEvent(
				"board.automation.error",
				fmt.Sprintf("board automation %d macro %d: %v", event.AutomationRecordID, event.AutomationActionTarget, err),
			)
		}
	}()
}

func (runtime *Runtime) observeRFGesture(event native.DeviceEvent) {
	// Capture receptions remain visible, but their delayed releases must not
	// turn into a newly enabled tap after learning has been stopped.
	if runtime.RFLearnState().Active {
		return
	}
	now := time.Now()
	runtime.mu.RLock()
	wireSession := runtime.session
	runtime.mu.RUnlock()
	var wireProgress link.RFClockObservation
	var haveWireProgress bool
	if wireSession != nil && event.Timed {
		wireProgress, haveWireProgress = wireSession.RFReceiveProgress(event.RFCode, event.RFBits, event.RFProtocol)
	}
	key := rfGestureKey{
		code: event.RFCode, bits: event.RFBits, protocol: event.RFProtocol,
	}
	gesture := ""
	var expiredClick *native.DeviceEvent
	var released *rfReleasedGesture
	additionalGesture := ""
	runtime.rfMu.Lock()
	if runtime.rfGestures == nil {
		runtime.rfGestures = make(map[rfGestureKey]*rfGestureState)
	}
	if runtime.rfClicks == nil {
		runtime.rfClicks = make(map[rfGestureKey]*rfClickState)
	}
	state := runtime.rfGestures[key]
	continued := state != nil && now.Sub(state.lastSeen) <= rfReleaseAfter
	if state != nil && state.deviceTimed && event.Timed {
		continued = uint32(event.DeviceMicros-state.event.DeviceMicros) <= uint32(rfReleaseAfter/time.Microsecond) && state.wireSession == wireSession
		if haveWireProgress && state.wireSession == wireSession && wireProgress.ContainsReceipt(state.event.DeviceMicros) && wireProgress.ContainsReceipt(event.DeviceMicros) {
			continued = true
		}
	}
	if !continued {
		if state != nil && state.timer != nil {
			state.timer.Stop()
		}
		if state != nil {
			value := runtime.releaseRFStateLocked(key, state)
			released = &value
		}
		double := false
		if pending := runtime.rfClicks[key]; pending != nil {
			pending.timer.Stop()
			delete(runtime.rfClicks, key)
			withinDouble := now.Sub(pending.releasedAt) <= rfDoubleClickAfter
			if event.Timed && pending.event.Timed {
				delta := uint32(event.DeviceMicros - pending.event.DeviceMicros)
				withinDouble = delta >= uint32(rfReleaseAfter/time.Microsecond) && delta-uint32(rfReleaseAfter/time.Microsecond) <= uint32(rfDoubleClickAfter/time.Microsecond)
			}
			if withinDouble {
				double = true
			} else {
				value := pending.event
				expiredClick = &value
			}
		}
		state = &rfGestureState{
			firstSeen: now, lastSeen: now, lastRepeat: now, event: event,
			double:            double,
			firstDeviceMicros: event.DeviceMicros, deviceTimed: event.Timed,
		}
		if event.Timed {
			state.wireSession = wireSession
			if haveWireProgress && wireProgress.ContainsReceipt(event.DeviceMicros) {
				state.firstDeviceMicros = wireProgress.FirstReceiptMicros
			}
		}
		runtime.rfGestures[key] = state
		gesture = "down"
		if state.deviceTimed && time.Duration(uint32(event.DeviceMicros-state.firstDeviceMicros))*time.Microsecond >= rfHoldAfter {
			state.held = true
			additionalGesture = "hold"
		}
	} else {
		state.lastSeen = now
		state.event = event
		heldFor := now.Sub(state.firstSeen)
		if state.deviceTimed && event.Timed {
			heldFor = time.Duration(uint32(event.DeviceMicros-state.firstDeviceMicros)) * time.Microsecond
		}
		if !state.held && heldFor >= rfHoldAfter {
			state.held = true
			state.lastRepeat = now
			gesture = "hold"
		} else if state.held &&
			now.Sub(state.lastRepeat) >= rfRepeatInterval(heldFor) {
			state.lastRepeat = now
			gesture = "repeat"
		}
	}
	if state.timer != nil {
		state.timer.Stop()
	}
	state.timer = time.AfterFunc(rfReleaseAfter, func() {
		runtime.finishRFGesture(key, state)
	})
	runtime.rfMu.Unlock()
	if released != nil {
		runtime.publishRFRelease(*released)
	}
	if expiredClick != nil {
		runtime.publishRFGesture(*expiredClick, "click")
	}
	if gesture != "" {
		runtime.publishRFGesture(event, gesture)
	}
	if additionalGesture != "" {
		runtime.publishRFGesture(event, additionalGesture)
	}
}

func (runtime *Runtime) finishRFGesture(
	key rfGestureKey,
	state *rfGestureState,
) {
	runtime.rfMu.Lock()
	if runtime.rfGestures[key] != state {
		runtime.rfMu.Unlock()
		return
	}
	if state.wireSession != nil {
		runtime.mu.RLock()
		currentOwner := runtime.session == state.wireSession && runtime.sessionUsableLocked()
		runtime.mu.RUnlock()
		if !currentOwner {
			delete(runtime.rfGestures, key)
			runtime.rfMu.Unlock()
			return
		}
		select {
		case <-state.wireSession.Done():
			delete(runtime.rfGestures, key)
			runtime.rfMu.Unlock()
			return // A lost source can never produce a toggle on its replacement.
		default:
		}
		progress, known := state.wireSession.RFReceiveProgress(key.code, key.bits, key.protocol)
		if !known || !progress.ReceiptTimed {
			// Bounded-cache eviction or an untimed replacement loses the radio
			// evidence. Host inactivity cannot justify a timed-source Tap or
			// hold-end, so discard without publishing an action-bearing release.
			delete(runtime.rfGestures, key)
			runtime.rfMu.Unlock()
			return
		}
		if progress.ReceiptMicros != state.event.DeviceMicros || !progress.QuietFor(rfReleaseAfter) {
			if state.timer != nil {
				state.timer.Stop()
			}
			state.timer = time.AfterFunc(50*time.Millisecond, func() { runtime.finishRFGesture(key, state) })
			if progress.ReceiptMicros == state.event.DeviceMicros && time.Since(progress.ClockSeen) > rfReleaseAfter && runtime.rfClockProbe.CompareAndSwap(false, true) {
				go runtime.probeRFReleaseClock(state)
			}
			runtime.rfMu.Unlock()
			return // Host inactivity is not proof of radio silence on timed boards.
		}
	}
	// Stop can lose a race with a callback already running. A fresh reception
	// keeps this same state alive; the obsolete callback must not release it.
	if remaining := rfReleaseAfter - time.Since(state.lastSeen); remaining > 0 {
		if state.timer != nil {
			state.timer.Stop()
		}
		state.timer = time.AfterFunc(remaining, func() { runtime.finishRFGesture(key, state) })
		runtime.rfMu.Unlock()
		return
	}
	released := runtime.releaseRFStateLocked(key, state)
	runtime.rfMu.Unlock()
	runtime.publishRFRelease(released)
}

type rfReleasedGesture struct {
	event        native.DeviceEvent
	held, double bool
}

func (runtime *Runtime) releaseRFStateLocked(key rfGestureKey, state *rfGestureState) rfReleasedGesture {
	delete(runtime.rfGestures, key)
	if !state.held && !state.double {
		if runtime.rfClicks == nil {
			runtime.rfClicks = make(map[rfGestureKey]*rfClickState)
		}
		click := &rfClickState{releasedAt: time.Now(), event: state.event, wireSession: state.wireSession}
		click.timer = time.AfterFunc(rfDoubleClickAfter, func() {
			runtime.finishRFClick(key, click)
		})
		runtime.rfClicks[key] = click
	}
	return rfReleasedGesture{state.event, state.held, state.double}
}

func (runtime *Runtime) publishRFRelease(value rfReleasedGesture) {
	runtime.publishRFGesture(value.event, "up")
	if value.held {
		runtime.publishRFGesture(value.event, "hold-end")
	} else {
		runtime.publishRFGesture(value.event, "tap")
	}
	if value.double {
		runtime.publishRFGesture(value.event, "double-click")
	}
}

func (runtime *Runtime) finishRFClick(
	key rfGestureKey,
	click *rfClickState,
) {
	runtime.rfMu.Lock()
	if runtime.rfClicks[key] != click {
		runtime.rfMu.Unlock()
		return
	}
	if click.wireSession != nil && click.event.Timed {
		runtime.mu.RLock()
		currentOwner := runtime.session == click.wireSession && runtime.sessionUsableLocked()
		runtime.mu.RUnlock()
		if !currentOwner {
			delete(runtime.rfClicks, key)
			runtime.rfMu.Unlock()
			return
		}
		select {
		case <-click.wireSession.Done():
			delete(runtime.rfClicks, key)
			runtime.rfMu.Unlock()
			return
		default:
		}
		progress, known := click.wireSession.RFReceiveProgress(key.code, key.bits, key.protocol)
		delta := uint32(progress.ReceiptMicros - click.event.DeviceMicros)
		if known && delta > uint32(rfReleaseAfter/time.Microsecond) && delta <= uint32((rfReleaseAfter+rfDoubleClickAfter)/time.Microsecond) {
			click.timer = time.AfterFunc(50*time.Millisecond, func() { runtime.finishRFClick(key, click) })
			runtime.rfMu.Unlock()
			return
		}
	}
	delete(runtime.rfClicks, key)
	event := click.event
	runtime.rfMu.Unlock()
	runtime.publishRFGesture(event, "click")
}

func rfRepeatInterval(heldFor time.Duration) time.Duration {
	switch {
	case heldFor >= 4*time.Second:
		return 60 * time.Millisecond
	case heldFor >= 2*time.Second:
		return 100 * time.Millisecond
	default:
		return 150 * time.Millisecond
	}
}

func (runtime *Runtime) publishRFGesture(
	event native.DeviceEvent,
	gesture string,
) {
	learned := "unlearned"
	haveID := event.RFLearnedID != 0xFF
	if haveID {
		learned = fmt.Sprintf("learned-id=%d", event.RFLearnedID)
	}
	runtime.publishEvent(Event{
		Kind: "rf.gesture",
		Text: fmt.Sprintf(
			"RF %s code=%d bits=%d protocol=%d %s",
			gesture,
			event.RFCode,
			event.RFBits,
			event.RFProtocol,
			learned,
		),
		Gesture: gesture, Source: "rf",
		RFCode: event.RFCode, RFBits: event.RFBits,
		RFProtocol: event.RFProtocol, RFPulseUS: event.RFPulseUS,
		RFID: event.RFLearnedID, HaveRFID: haveID,
	})
}

func (runtime *Runtime) publish(kind, text string, frame native.Frame) {
	event := Event{Kind: kind, Text: text, Frame: frame}
	// Frames reaching this helper came from the device-facing serial pump. Keep
	// that provenance in every normalized event envelope, not only in the
	// special host-menu branches, so REST/RPC/WebSocket consumers can distinguish
	// board activity from host-generated notices.
	if frame.Opcode != 0 {
		event.Source = "board"
		event.Target = "host"
	}
	if frame.Opcode == native.OpEvent {
		if parsed, err := native.ParseDeviceEvent(frame.Payload); err == nil &&
			parsed.Type == native.EventReset {
			event.ResetCause = parsed.ResetCause
			event.ResetCount = parsed.ResetCount
		}
	}
	runtime.publishEvent(event)
}

func (runtime *Runtime) publishConnection(lifecycle string, port ports.Info, reason string) bool {
	state := lifecycle
	if lifecycle == "connect" || lifecycle == "reconnected" {
		state = "connected"
	} else if lifecycle == "disconnect" {
		state = "disconnected"
	}
	return runtime.publishConnectionEvent(
		"connection", lifecycle, port, reason, state,
	)
}

func (runtime *Runtime) connectionProgressEventLocked(phase string) Event {
	candidate := runtime.connectionCandidate
	metadata := map[string]string{
		"phase":   phase,
		"attempt": strconv.FormatUint(runtime.connectionAttempt, 10),
	}
	if candidate.Name != "" {
		metadata["port"] = candidate.Name
	}
	if !runtime.connectionAttemptStart.IsZero() {
		metadata["attempt_started_at"] = runtime.connectionAttemptStart.Format(time.RFC3339Nano)
	}
	if !runtime.connectionNextRetry.IsZero() {
		metadata["next_retry_at"] = runtime.connectionNextRetry.Format(time.RFC3339Nano)
	}
	if runtime.connectionRetryDelay > 0 {
		metadata["retry_delay_ms"] = strconv.FormatInt(runtime.connectionRetryDelay.Milliseconds(), 10)
	}
	return Event{
		Kind: "connection.progress", Stream: EventStreamState,
		Lifecycle: phase, State: runtime.connectionState,
		Port: candidate, Reason: runtime.connectionReason,
		Source: "host", Target: "app.clients", Metadata: metadata,
		Text: "connection " + strings.ReplaceAll(phase, "_", " "),
	}
}

func (runtime *Runtime) publishUSBConnection(
	kind string,
	lifecycle string,
	port ports.Info,
	reason string,
	state string,
) bool {
	return runtime.publishConnectionEvent(kind, lifecycle, port, reason, state)
}

func (runtime *Runtime) publishConnectionEvent(
	kind string,
	lifecycle string,
	port ports.Info,
	reason string,
	state string,
) bool {
	signature := connectionEventSignature{
		Lifecycle: lifecycle, State: state, Reason: reason,
		Port: port.Name, VID: port.VID, PID: port.PID,
		Serial: port.SerialNumber, InstanceID: port.InstanceID,
	}
	deduplicationKey := kind
	if strings.HasPrefix(kind, "usb.") {
		deduplicationKey = "usb"
	}
	runtime.connectionEventMu.Lock()
	if runtime.connectionEvents == nil {
		runtime.connectionEvents = make(map[string]connectionEventSignature)
	}
	if previous, ok := runtime.connectionEvents[deduplicationKey]; ok && previous == signature {
		runtime.connectionEventMu.Unlock()
		return false
	}
	runtime.connectionEvents[deduplicationKey] = signature
	runtime.connectionEventMu.Unlock()

	text := lifecycle
	if port.Name != "" {
		text += " " + port.Name
	}
	if reason != "" {
		text += ": " + reason
	}
	event := Event{
		Kind: kind, Text: text,
		Lifecycle: lifecycle, Port: port, Reason: reason, State: state,
	}
	if strings.HasPrefix(kind, "usb.") {
		event.Source = "host"
		event.Target = "app.clients"
	}
	runtime.publishEvent(event)
	return true
}

func (runtime *Runtime) publishEvent(event Event) Event {
	event.Stream = strings.ToLower(strings.TrimSpace(event.Stream))
	if event.Stream == "" {
		event.Stream = EventStreamForKind(event.Kind)
	}
	if event.Metadata != nil {
		metadata := make(map[string]string, len(event.Metadata))
		for key, value := range event.Metadata {
			metadata[key] = value
		}
		event.Metadata = metadata
	}
	runtime.eventMu.Lock()
	runtime.nextEventID++
	event.ID = runtime.nextEventID
	event.Time = time.Now()
	runtime.recordRFReceptionLocked(&event)
	runtime.eventLog = append(runtime.eventLog, event)
	if len(runtime.eventLog) > 512 {
		runtime.eventLog = retainSliceSuffix(runtime.eventLog, len(runtime.eventLog)-512)
	}
	if event.Stream == EventStreamActivity {
		runtime.activityLog = append(runtime.activityLog, event)
		if len(runtime.activityLog) > 512 {
			runtime.activityLog = retainSliceSuffix(runtime.activityLog, len(runtime.activityLog)-512)
		}
	}
	// Keep the RF manager's bounded history independently of high-rate media
	// and board activity. Bridge echoes are not a second local reception.
	if strings.HasPrefix(event.Kind, "rf.") && event.Source != "bridge" {
		runtime.rfActivityLog = append(runtime.rfActivityLog, event)
		if len(runtime.rfActivityLog) > 20 {
			runtime.rfActivityLog = retainSliceSuffix(runtime.rfActivityLog, len(runtime.rfActivityLog)-20)
		}
	}
	close(runtime.eventNotify)
	runtime.eventNotify = make(chan struct{})
	runtime.eventMu.Unlock()
	runtime.recordTimeline(event)
	select {
	case runtime.events <- event:
	default:
		select {
		case <-runtime.events:
		default:
		}
		select {
		case runtime.events <- event:
		default:
		}
	}
	return event
}
