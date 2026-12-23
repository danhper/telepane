// Package wire defines the telepane protocol: the messages and how they are
// framed on a connection. See docs/protocol.md.
package wire

import (
	"time"

	"github.com/fxamacker/cbor/v2"
)

// ProtoVersion is the protocol version this build speaks.
const ProtoVersion = 1

// DefaultPort is the TCP port a daemon listens on unless configured otherwise.
const DefaultPort = 29808

// Type identifies a message on the wire.
type Type uint8

// Message types. Numbers are part of the protocol and must not be reused.
const (
	TypeHello    Type = 1
	TypeHelloAck Type = 2
	TypePing     Type = 3
	TypePong     Type = 4

	TypeResize Type = 10
	TypeInput  Type = 11
	TypeAck    Type = 12

	TypeFrame Type = 20
	TypeEvent Type = 21

	TypeInventory Type = 30
	TypeStateFile Type = 31

	TypeRequest  Type = 40
	TypeResponse Type = 41
)

// Message is anything that can be sent on a Conn.
type Message interface {
	WireType() Type
}

// Session kinds carried in Hello.Kind.
const (
	KindAttach = "attach"
	KindFleet  = "fleet"
	KindRPC    = "rpc"
)

// Hello is the first message a client sends.
type Hello struct {
	Proto   int    `cbor:"1,keyasint"`
	Kind    string `cbor:"2,keyasint"`
	Host    string `cbor:"3,keyasint,omitempty"`
	Version string `cbor:"4,keyasint,omitempty"`
	// Compress reports that the client can read a zstd-compressed server stream.
	Compress bool          `cbor:"5,keyasint,omitempty"`
	Attach   *AttachParams `cbor:"6,keyasint,omitempty"`
}

// AttachParams selects the pane an attach session shows.
type AttachParams struct {
	// Pane is a tmux pane id such as "%12".
	Pane string `cbor:"1,keyasint"`
	Cols int    `cbor:"2,keyasint"`
	Rows int    `cbor:"3,keyasint"`
	// ReadOnly makes the server drop Input and never resize the pane.
	ReadOnly bool `cbor:"4,keyasint,omitempty"`
	// Scrollback is the most lines of the pane's history the viewer keeps in
	// its terminal's scrollback. Zero asks for none.
	Scrollback int `cbor:"5,keyasint,omitempty"`
}

// HelloAck is the server's reply to Hello.
type HelloAck struct {
	Proto       int    `cbor:"1,keyasint"`
	Host        string `cbor:"2,keyasint,omitempty"`
	Version     string `cbor:"3,keyasint,omitempty"`
	TmuxVersion string `cbor:"4,keyasint,omitempty"`
	OK          bool   `cbor:"5,keyasint"`
	Error       string `cbor:"6,keyasint,omitempty"`
	// Compress reports that everything after this message is zstd-compressed.
	Compress bool `cbor:"7,keyasint,omitempty"`
	// Scrollback reports that the server sends the pane's history, as the
	// attach parameters asked.
	Scrollback bool `cbor:"8,keyasint,omitempty"`
	// OS and Arch are the server's runtime.GOOS and runtime.GOARCH, so that a
	// client can pick the right binary for it.
	OS   string `cbor:"9,keyasint,omitempty"`
	Arch string `cbor:"10,keyasint,omitempty"`
}

// Ping is a liveness and round-trip probe. T is opaque to the receiver.
type Ping struct {
	T int64 `cbor:"1,keyasint"`
}

// Pong echoes the T of the Ping it answers.
type Pong struct {
	T int64 `cbor:"1,keyasint"`
}

// Resize reports the viewer's terminal size.
type Resize struct {
	Cols int `cbor:"1,keyasint"`
	Rows int `cbor:"2,keyasint"`
}

// Input carries raw bytes typed at the viewer. Seq starts at 1.
type Input struct {
	Seq  uint64 `cbor:"1,keyasint"`
	Data []byte `cbor:"2,keyasint"`
}

// Ack reports that the viewer has painted every frame up to Frame.
type Ack struct {
	Frame uint64 `cbor:"1,keyasint"`
}

// Cursor shapes, matching tmux's cursor_shape format.
const (
	CursorDefault   = 0
	CursorBlock     = 1
	CursorUnderline = 2
	CursorBar       = 3
)

// Cursor is the cursor of a pane.
type Cursor struct {
	X       int  `cbor:"1,keyasint"`
	Y       int  `cbor:"2,keyasint"`
	Visible bool `cbor:"3,keyasint,omitempty"`
	Shape   int  `cbor:"4,keyasint,omitempty"`
	Blink   bool `cbor:"5,keyasint,omitempty"`
}

// Key modes, from tmux's pane_key_mode.
const (
	KeyModeLegacy = 0 // "VT10x"
	KeyModeExt1   = 1 // "Ext 1": modifyOtherKeys 1
	KeyModeExt2   = 2 // "Ext 2": modifyOtherKeys 2
)

// Modes is the input-related state of a pane that the viewer mirrors onto its
// own terminal so that keys and mouse events are encoded as the remote program
// expects.
type Modes struct {
	// Alt reports that the pane shows its alternate screen.
	Alt bool `cbor:"1,keyasint,omitempty"`
	// Private lists the DEC private modes set in the pane, ascending.
	Private []int `cbor:"2,keyasint,omitempty"`
	KeyMode int   `cbor:"3,keyasint,omitempty"`
	// Keypad reports application keypad mode.
	Keypad bool `cbor:"4,keyasint,omitempty"`
}

// Line is one row of a frame.
type Line struct {
	Y int `cbor:"1,keyasint"`
	// Data reproduces the row when written from column 0 of a blank row with
	// default attributes.
	Data []byte `cbor:"2,keyasint,omitempty"`
}

// Frame carries the rows that changed since the previous frame, with the
// pane's cursor, modes and size.
type Frame struct {
	ID uint64 `cbor:"1,keyasint"`
	// Full reports that Lines holds every row and that the viewer must discard
	// its previous state.
	Full bool `cbor:"2,keyasint,omitempty"`
	// InputSeq is the highest Input.Seq passed to tmux before the capture.
	InputSeq uint64 `cbor:"3,keyasint,omitempty"`
	Cols     int    `cbor:"4,keyasint"`
	Rows     int    `cbor:"5,keyasint"`
	Cursor   Cursor `cbor:"6,keyasint"`
	Modes    Modes  `cbor:"7,keyasint"`
	Title    string `cbor:"8,keyasint,omitempty"`
	Lines    []Line `cbor:"9,keyasint,omitempty"`
	// History holds rows that left the top of the pane for its history, oldest
	// first, each in the format of Line.Data. They follow the last history row
	// the viewer was sent, and none of them is later than the screen this
	// frame describes. The viewer appends them to its scrollback before it
	// paints the frame.
	History [][]byte `cbor:"10,keyasint,omitempty"`
	// HistoryReset reports that History does not continue what the viewer
	// holds: it drops its scrollback first.
	HistoryReset bool `cbor:"11,keyasint,omitempty"`
}

// Event kinds.
const (
	EventExit      = "exit"
	EventNotice    = "notice"
	EventBell      = "bell"
	EventClipboard = "clipboard"
	// EventSynced, in a fleet session, marks the end of the initial batch of
	// StateFile messages: the subscriber may now drop mirrored files it holds
	// that were not in the batch.
	EventSynced = "synced"
)

// Event is an out-of-band notification from the server to a viewer.
type Event struct {
	Kind string `cbor:"1,keyasint"`
	Text string `cbor:"2,keyasint,omitempty"`
	Data []byte `cbor:"3,keyasint,omitempty"`
}

// Pane describes one tmux pane in an inventory.
type Pane struct {
	ID              string `cbor:"1,keyasint"`
	Session         string `cbor:"2,keyasint,omitempty"`
	SessionID       string `cbor:"3,keyasint,omitempty"`
	Window          string `cbor:"4,keyasint,omitempty"`
	WindowID        string `cbor:"5,keyasint,omitempty"`
	WindowIndex     int    `cbor:"6,keyasint,omitempty"`
	Index           int    `cbor:"7,keyasint,omitempty"`
	PID             int    `cbor:"8,keyasint,omitempty"`
	Command         string `cbor:"9,keyasint,omitempty"`
	Path            string `cbor:"10,keyasint,omitempty"`
	Title           string `cbor:"11,keyasint,omitempty"`
	Cols            int    `cbor:"12,keyasint,omitempty"`
	Rows            int    `cbor:"13,keyasint,omitempty"`
	Active          bool   `cbor:"14,keyasint,omitempty"`
	WindowActive    bool   `cbor:"15,keyasint,omitempty"`
	SessionAttached int    `cbor:"16,keyasint,omitempty"`
	Alt             bool   `cbor:"17,keyasint,omitempty"`
	Dead            bool   `cbor:"18,keyasint,omitempty"`
	// Activity is the unix time of the last activity in the pane's window.
	Activity int64 `cbor:"19,keyasint,omitempty"`
	// Options holds the tmux user options requested in the config, by name.
	Options map[string]string `cbor:"20,keyasint,omitempty"`
}

// Inventory is the complete list of panes on a host.
type Inventory struct {
	Host        string `cbor:"1,keyasint"`
	Seq         uint64 `cbor:"2,keyasint"`
	Time        int64  `cbor:"3,keyasint"`
	Version     string `cbor:"4,keyasint,omitempty"`
	TmuxVersion string `cbor:"5,keyasint,omitempty"`
	TmuxRunning bool   `cbor:"6,keyasint,omitempty"`
	Panes       []Pane `cbor:"7,keyasint,omitempty"`
	// OS and Arch are the host's runtime.GOOS and runtime.GOARCH.
	OS   string `cbor:"9,keyasint,omitempty"`
	Arch string `cbor:"10,keyasint,omitempty"`
	// ActiveAt is the unix time, rounded down to 5 s, at which the user last
	// used a regular tmux client on this host; zero when none is attached.
	ActiveAt int64 `cbor:"8,keyasint,omitempty"`
}

// StateFile is one mirrored file that changed or was removed.
type StateFile struct {
	Channel string `cbor:"1,keyasint"`
	// Path is relative to the channel root and uses forward slashes.
	Path    string `cbor:"2,keyasint"`
	Data    []byte `cbor:"3,keyasint,omitempty"`
	Deleted bool   `cbor:"4,keyasint,omitempty"`
	ModTime int64  `cbor:"5,keyasint,omitempty"`
}

// RPC methods.
const (
	MethodNewWindow = "new-window"
	MethodKillPane  = "kill-pane"
	// MethodCapturePane returns the text a pane shows.
	MethodCapturePane = "capture-pane"
	// MethodPutImage uploads a PNG image, in chunks, and puts it on the
	// host's clipboard. See PutImageParams.
	MethodPutImage = "put-image"
	// MethodInstallBinary uploads a new telepane executable in chunks and, with
	// the last chunk, replaces the daemon's own binary.
	MethodInstallBinary = "install-binary"
	// MethodNotify raises a desktop notification, routed to the machine the
	// user is using when the parameters ask for it.
	MethodNotify = "notify"
	// The teleport methods move what runs in a pane to another machine. See
	// "Teleport" in docs/protocol.md.
	MethodTeleportInspect = "teleport-inspect"
	MethodTeleportPrepare = "teleport-prepare"
	MethodTeleportExport  = "teleport-export"
	MethodTeleportRead    = "teleport-read"
	MethodTeleportWrite   = "teleport-write"
	MethodTeleportImport  = "teleport-import"
	MethodTeleportFinish  = "teleport-finish"
)

// Kinds of program a teleport can move, in TeleportInspectResult.Kind.
const (
	TeleportKindShell  = "shell"
	TeleportKindClaude = "claude"
	TeleportKindCodex  = "codex"
	TeleportKindAgy    = "agy"
)

// The parts of a teleport that travel as files, in TeleportBlob.Name.
const (
	// TeleportBundle is a git bundle with the snapshot of the work tree.
	TeleportBundle = "bundle"
	// TeleportHistory is the pane's scrollback, ready to be written to a
	// terminal.
	TeleportHistory = "history"
	// TeleportTranscript is the agent's conversation file (Claude Code JSONL,
	// Codex rollout JSONL, or Antigravity conversation SQLite DB).
	TeleportTranscript = "transcript"
	// TeleportAnnotation is an optional metadata file alongside the agent's
	// conversation (such as Antigravity's annotations/<id>.pbtxt).
	TeleportAnnotation = "annotation"
	// TeleportCodexBase followed by a UUID names a parent rollout prefix
	// referenced by a paginated Codex fork.
	TeleportCodexBase = "codex-base-"
)

// Limits of the teleport methods.
const (
	// TeleportTimeout bounds a request that can process a whole work tree.
	TeleportTimeout = 10 * time.Minute
	// TeleportChunk is the most blob bytes one request or response carries.
	// It is small because a daemon gives every write 10 s: a chunk has to
	// get through a slow link in that time, and a bundle does not compress.
	TeleportChunk = 256 << 10
	// MaxTeleportBlob is the largest blob a daemon takes or offers.
	MaxTeleportBlob = 512 << 20
	// MaxTeleportHave is the most commit ids a prepare result lists.
	MaxTeleportHave = 4096
)

// Limits of MethodInstallBinary.
const (
	// MaxInstallSize is the largest binary a daemon accepts.
	MaxInstallSize = 64 << 20
	// InstallChunkSize is the chunk size clients use. A daemon accepts chunks
	// up to MaxInstallChunk.
	InstallChunkSize = 4 << 20
	MaxInstallChunk  = 8 << 20
)

// MaxImage is the largest image MethodPutImage takes.
const MaxImage = 20 << 20

// ImageChunk is the most image bytes one MethodPutImage request carries, well
// below the message limit.
const ImageChunk = 4 << 20

// Request is an RPC call.
type Request struct {
	ID     uint64          `cbor:"1,keyasint"`
	Method string          `cbor:"2,keyasint"`
	Params cbor.RawMessage `cbor:"3,keyasint,omitempty"`
}

// Response answers the Request with the same ID.
type Response struct {
	ID     uint64          `cbor:"1,keyasint"`
	OK     bool            `cbor:"2,keyasint"`
	Error  string          `cbor:"3,keyasint,omitempty"`
	Result cbor.RawMessage `cbor:"4,keyasint,omitempty"`
}

// NewWindowParams are the parameters of MethodNewWindow.
type NewWindowParams struct {
	Dir     string            `cbor:"1,keyasint,omitempty"`
	Name    string            `cbor:"2,keyasint,omitempty"`
	Command []string          `cbor:"3,keyasint,omitempty"`
	Session string            `cbor:"4,keyasint,omitempty"`
	Env     map[string]string `cbor:"5,keyasint,omitempty"`
}

// NewWindowResult is the result of MethodNewWindow.
type NewWindowResult struct {
	Pane    string `cbor:"1,keyasint"`
	Window  string `cbor:"2,keyasint,omitempty"`
	Session string `cbor:"3,keyasint,omitempty"`
}

// PaneRef names a pane in RPC parameters.
type PaneRef struct {
	Pane string `cbor:"1,keyasint"`
}

// CapturePaneParams are the parameters of MethodCapturePane. Lines limits the
// result to the last Lines rows; zero means every row. ANSI preserves escape
// sequences (tmux -e). History includes history rows above the visible screen:
// positive N includes the last N history rows, negative includes all history.
type CapturePaneParams struct {
	Pane    string `cbor:"1,keyasint"`
	Lines   int    `cbor:"2,keyasint,omitempty"`
	ANSI    bool   `cbor:"3,keyasint,omitempty"`
	History int    `cbor:"4,keyasint,omitempty"`
}

// CapturePaneResult is the result of MethodCapturePane: the visible rows as
// plain text, without trailing blank rows.
type CapturePaneResult struct {
	Rows []string `cbor:"1,keyasint,omitempty"`
}

// PutImageParams are the parameters of MethodPutImage. An image travels as
// consecutive chunks on one RPC connection: the first has Offset 0 and starts
// a new upload of Size bytes, replacing any unfinished one on the connection;
// each next one starts where the previous ended. The response to the chunk
// that completes the image carries the result; the others answer with an
// empty result. An unfinished upload is dropped with its connection.
type PutImageParams struct {
	Size   int64  `cbor:"1,keyasint"`
	Offset int64  `cbor:"2,keyasint"`
	Data   []byte `cbor:"3,keyasint,omitempty"`
}

// PutImageResult is the result of the MethodPutImage request that completes
// an image.
type PutImageResult struct {
	// Path is where the host stored the image.
	Path string `cbor:"1,keyasint,omitempty"`
	// Clipboard reports that the image is on the host's clipboard.
	Clipboard bool `cbor:"2,keyasint,omitempty"`
}

// InstallBinaryParams are the parameters of MethodInstallBinary, one call per
// chunk. A call with Offset 0 starts an upload and carries Size and SHA256; the
// others must continue the upload Upload, at the offset the daemon expects.
type InstallBinaryParams struct {
	// Upload identifies the upload; the client picks it.
	Upload string `cbor:"1,keyasint"`
	Offset int64  `cbor:"2,keyasint,omitempty"`
	Data   []byte `cbor:"3,keyasint,omitempty"`
	// Size is the total size of the binary. First chunk only.
	Size int64 `cbor:"4,keyasint,omitempty"`
	// SHA256 is the digest of the whole binary, checked when the last chunk
	// arrives. First chunk only.
	SHA256 []byte `cbor:"5,keyasint,omitempty"`
	// Version names the release being installed, for the daemon's log.
	Version string `cbor:"6,keyasint,omitempty"`
}

// InstallBinaryResult is the result of MethodInstallBinary.
type InstallBinaryResult struct {
	// Received is how many bytes of the upload the daemon holds.
	Received int64 `cbor:"1,keyasint"`
	// Done reports that the binary was verified and installed.
	Done bool `cbor:"2,keyasint,omitempty"`
	// Restarting reports that the daemon is about to exit so that its service
	// manager starts the new binary. When Done and not Restarting, the daemon
	// has to be restarted by hand.
	Restarting bool `cbor:"3,keyasint,omitempty"`
}

// NotifyParams are the parameters of MethodNotify. Host and Pane name the pane
// the notification is about; the daemon fills Host in when it is empty. With
// Route the receiving daemon picks the machine that shows the notification;
// without it the notification is shown on the receiving machine.
type NotifyParams struct {
	Title string `cbor:"1,keyasint"`
	Body  string `cbor:"2,keyasint,omitempty"`
	Host  string `cbor:"3,keyasint,omitempty"`
	Pane  string `cbor:"4,keyasint,omitempty"`
	// Key makes a repeat of the same notification within 30 s a no-op.
	Key   string `cbor:"5,keyasint,omitempty"`
	Route bool   `cbor:"6,keyasint,omitempty"`
}

// Outcomes of MethodNotify, in NotifyResult.Status.
const (
	NotifyDelivered  = "delivered"
	NotifySuppressed = "suppressed"
	NotifyDuplicate  = "duplicate"
)

// NotifyResult is the result of MethodNotify. Host is the machine that
// handled it.
type NotifyResult struct {
	Status string `cbor:"1,keyasint"`
	Host   string `cbor:"2,keyasint,omitempty"`
}

// WireType implementations.

func (*Hello) WireType() Type     { return TypeHello }
func (*HelloAck) WireType() Type  { return TypeHelloAck }
func (*Ping) WireType() Type      { return TypePing }
func (*Pong) WireType() Type      { return TypePong }
func (*Resize) WireType() Type    { return TypeResize }
func (*Input) WireType() Type     { return TypeInput }
func (*Ack) WireType() Type       { return TypeAck }
func (*Frame) WireType() Type     { return TypeFrame }
func (*Event) WireType() Type     { return TypeEvent }
func (*Inventory) WireType() Type { return TypeInventory }
func (*StateFile) WireType() Type { return TypeStateFile }
func (*Request) WireType() Type   { return TypeRequest }
func (*Response) WireType() Type  { return TypeResponse }

var registry = map[Type]func() Message{
	TypeHello:     func() Message { return new(Hello) },
	TypeHelloAck:  func() Message { return new(HelloAck) },
	TypePing:      func() Message { return new(Ping) },
	TypePong:      func() Message { return new(Pong) },
	TypeResize:    func() Message { return new(Resize) },
	TypeInput:     func() Message { return new(Input) },
	TypeAck:       func() Message { return new(Ack) },
	TypeFrame:     func() Message { return new(Frame) },
	TypeEvent:     func() Message { return new(Event) },
	TypeInventory: func() Message { return new(Inventory) },
	TypeStateFile: func() Message { return new(StateFile) },
	TypeRequest:   func() Message { return new(Request) },
	TypeResponse:  func() Message { return new(Response) },
}

// Marshal encodes v as CBOR, for RPC params and results.
func Marshal(v any) (cbor.RawMessage, error) {
	return cbor.Marshal(v)
}

// Unmarshal decodes CBOR produced by Marshal.
func Unmarshal(data []byte, v any) error {
	return cbor.Unmarshal(data, v)
}

// TeleportGit describes the git work tree a pane works in.
type TeleportGit struct {
	// Root is the top of the work tree on the source machine.
	Root string `cbor:"1,keyasint"`
	// Subdir is the pane's directory relative to Root, with forward slashes,
	// empty when the pane is at the root.
	Subdir string `cbor:"2,keyasint,omitempty"`
	// Branch is the branch HEAD is on, empty when it is detached.
	Branch string `cbor:"3,keyasint,omitempty"`
	// Head is the commit HEAD names.
	Head string `cbor:"4,keyasint"`
	// Snapshot is the commit that holds the work tree as it was exported:
	// Head itself when nothing was changed, else a child of Head. Export only.
	Snapshot string `cbor:"5,keyasint,omitempty"`
}

// TeleportClaude describes a Claude Code session.
type TeleportClaude struct {
	// Session is the session id, the argument of `claude --resume`.
	Session string `cbor:"1,keyasint"`
	// ConfigDir is the source's Claude Code configuration directory, and
	// ConfigSet whether CLAUDE_CONFIG_DIR named it rather than the default.
	ConfigDir string `cbor:"2,keyasint,omitempty"`
	ConfigSet bool   `cbor:"3,keyasint,omitempty"`
	// Busy reports that the agent was working when it was inspected.
	Busy bool `cbor:"4,keyasint,omitempty"`
}

// TeleportCodex describes the Codex session of a pane.
type TeleportCodex struct {
	// Session is the session id (UUID), the argument of `codex resume`.
	Session string `cbor:"1,keyasint"`
	// ConfigDir is the source's CODEX_HOME, and ConfigSet whether CODEX_HOME
	// named it rather than the default (~/.codex).
	ConfigDir string `cbor:"2,keyasint,omitempty"`
	ConfigSet bool   `cbor:"3,keyasint,omitempty"`
	// Busy reports that the agent was working when it was inspected.
	Busy bool `cbor:"4,keyasint,omitempty"`
	// RelPath is the rollout path relative to <config_dir>/sessions with
	// forward slashes (for example "2026/12/13/rollout-...-<id>.jsonl").
	RelPath string `cbor:"5,keyasint,omitempty"`
}

// TeleportAgy describes the Antigravity CLI (agy) conversation of a pane.
type TeleportAgy struct {
	// Session is the conversation id (UUID), the argument of `agy --resume`.
	Session string `cbor:"1,keyasint"`
	// Busy reports that the agent was working when it was inspected.
	Busy bool `cbor:"2,keyasint,omitempty"`
	// ConfigDir is the source's Antigravity data directory when non-default.
	ConfigDir string `cbor:"3,keyasint,omitempty"`
	ConfigSet bool   `cbor:"4,keyasint,omitempty"`
}

// TeleportInspectParams are the parameters of MethodTeleportInspect, and with
// Have set also of MethodTeleportExport.
type TeleportInspectParams struct {
	Pane string `cbor:"1,keyasint"`
	// IgnorePID is the process of the command that asks, when that command
	// was typed in the pane itself: the pane then counts as showing what
	// started it.
	IgnorePID int `cbor:"2,keyasint,omitempty"`
	// Force moves a pane whose agent is busy, or that has other programs
	// running in it, which are lost.
	Force bool `cbor:"3,keyasint,omitempty"`
	// Have lists commits the target has, so that the bundle leaves out what
	// they reach. Export only.
	Have []string `cbor:"4,keyasint,omitempty"`
	// NoHistory leaves the scrollback behind. Export only.
	NoHistory bool `cbor:"5,keyasint,omitempty"`
}

// TeleportInspectResult says what a pane runs and where. It is the result of
// MethodTeleportInspect.
type TeleportInspectResult struct {
	// Kind is TeleportKindShell, TeleportKindClaude, TeleportKindCodex or
	// TeleportKindAgy.
	Kind string `cbor:"1,keyasint"`
	// Dir is the pane's working directory and Home the user's home, both on
	// the source machine.
	Dir  string `cbor:"2,keyasint"`
	Home string `cbor:"3,keyasint,omitempty"`
	// Git is nil when Dir is not in a git work tree.
	Git    *TeleportGit    `cbor:"4,keyasint,omitempty"`
	Claude *TeleportClaude `cbor:"5,keyasint,omitempty"`
	// RootShell reports that the pane's first process is a shell, so that an
	// agent in it was started from a prompt.
	RootShell bool           `cbor:"6,keyasint,omitempty"`
	Codex     *TeleportCodex `cbor:"7,keyasint,omitempty"`
	Agy       *TeleportAgy   `cbor:"8,keyasint,omitempty"`
}

// TeleportBlob names one file of an export and its size.
type TeleportBlob struct {
	Name string `cbor:"1,keyasint"`
	Size int64  `cbor:"2,keyasint"`
	// RelPath is the original path under sessions/ for a Codex parent.
	RelPath string `cbor:"3,keyasint,omitempty"`
}

// TeleportExportResult is the result of MethodTeleportExport: what
// MethodTeleportInspect says, as it was when the export was made, and the
// files to fetch with MethodTeleportRead.
type TeleportExportResult struct {
	// ID names the export on the source and the import on the target.
	ID      string                `cbor:"1,keyasint"`
	Inspect TeleportInspectResult `cbor:"2,keyasint"`
	Blobs   []TeleportBlob        `cbor:"3,keyasint,omitempty"`
}

// TeleportPrepareParams are the parameters of MethodTeleportPrepare, sent to
// the target before anything is exported.
type TeleportPrepareParams struct {
	Inspect TeleportInspectResult `cbor:"1,keyasint"`
	// Dir, when set, is the directory on the target that stands for
	// Inspect.Dir. Otherwise the target uses the same path, with the source's
	// home replaced by its own.
	Dir string `cbor:"2,keyasint,omitempty"`
}

// TeleportPrepareResult is the result of MethodTeleportPrepare.
type TeleportPrepareResult struct {
	// Dir is the directory the new pane will start in.
	Dir string `cbor:"1,keyasint"`
	// Have lists commits of the target's repository, at most MaxTeleportHave.
	Have []string `cbor:"2,keyasint,omitempty"`
	// CodexOpen asks the client to retry preparation after a writer exits.
	CodexOpen bool `cbor:"3,keyasint,omitempty"`
}

// TeleportReadParams are the parameters of MethodTeleportRead.
type TeleportReadParams struct {
	ID     string `cbor:"1,keyasint"`
	Name   string `cbor:"2,keyasint"`
	Offset int64  `cbor:"3,keyasint,omitempty"`
}

// TeleportReadResult is the result of MethodTeleportRead: at most
// TeleportChunk bytes from Offset. EOF reports that they reach the end.
type TeleportReadResult struct {
	Data []byte `cbor:"1,keyasint,omitempty"`
	EOF  bool   `cbor:"2,keyasint,omitempty"`
}

// TeleportWriteParams are the parameters of MethodTeleportWrite. Offset must
// be the number of bytes the target already holds of the blob; offset 0
// starts it over.
type TeleportWriteParams struct {
	ID     string `cbor:"1,keyasint"`
	Name   string `cbor:"2,keyasint"`
	Offset int64  `cbor:"3,keyasint,omitempty"`
	Data   []byte `cbor:"4,keyasint,omitempty"`
}

// TeleportWriteResult is the result of MethodTeleportWrite.
type TeleportWriteResult struct {
	Received int64 `cbor:"1,keyasint"`
}

// TeleportImportParams are the parameters of MethodTeleportImport: the export
// to recreate from the blobs written under the same ID.
type TeleportImportParams struct {
	Export TeleportExportResult `cbor:"1,keyasint"`
	// Dir is as in TeleportPrepareParams.
	Dir string `cbor:"2,keyasint,omitempty"`
	// Session is the tmux session for the new window, as for new-window.
	Session string `cbor:"3,keyasint,omitempty"`
	// Force replaces an agent session that has diverged on the target.
	Force bool `cbor:"4,keyasint,omitempty"`
}

// TeleportFinishParams are the parameters of MethodTeleportFinish, which ends
// a teleport on either side: the daemon drops what it kept under ID. On the
// source, Pane is then killed, or with Viewer becomes a viewer of the pane
// that replaced it.
type TeleportFinishParams struct {
	ID   string `cbor:"1,keyasint"`
	Pane string `cbor:"2,keyasint,omitempty"`
	// Viewer is the target for `telepane attach`, HOST:PANE or PANE, and
	// ViewerAddr the daemon address to pass with it, if any.
	Viewer     string `cbor:"3,keyasint,omitempty"`
	ViewerAddr string `cbor:"4,keyasint,omitempty"`
	// IgnorePID is as in TeleportInspectParams. Before it touches Pane the
	// daemon checks that the pane still runs what was exported, and refuses
	// otherwise; Force skips that check.
	IgnorePID int  `cbor:"5,keyasint,omitempty"`
	Force     bool `cbor:"6,keyasint,omitempty"`
}

// TeleportImportResult is the result of MethodTeleportImport.
type TeleportImportResult struct {
	Pane    string `cbor:"1,keyasint"`
	Window  string `cbor:"2,keyasint,omitempty"`
	Session string `cbor:"3,keyasint,omitempty"`
	// Started reports that the program runs in the new pane. It is false
	// when an agent did not appear there in time; its conversation is on
	// the target all the same.
	Started bool `cbor:"4,keyasint,omitempty"`
	// Resume is the command that continues the agent's conversation, for
	// the user to run when Started is false.
	Resume string `cbor:"5,keyasint,omitempty"`
	// Backup is where the target kept a conversation that Force replaced.
	Backup string `cbor:"6,keyasint,omitempty"`
	// StartError describes a detected problem in the new pane, if any.
	StartError string `cbor:"7,keyasint,omitempty"`
}
