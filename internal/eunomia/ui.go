package eunomia

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gdamore/tcell/v2"
)

type formState struct {
	Values        [5]string
	Field, Cursor int
	EditID        string
	UpdatedAt     string // of the device opened for editing, to detect other writers
	FolderID      string
}
type action struct {
	Kind    string
	Folder  Folder
	Device  Device
	Session *Session
	Plan    HostKeyPlan
}
type openedSession struct {
	Session *Session
	Err     error
}
type preparedKey struct {
	Generation int
	Plan       HostKeyPlan
	Err        error
}
type resetKey struct {
	Target string
	Err    error
}
type sessionMark struct {
	Unread, Exited bool
	Failure        string
}
type scanState struct {
	Ranges                                           []ScanRange
	RangeIndex, Selected, Checked, Total, Generation int
	Results                                          []Found
	Running, HasRun, Editing                         bool
	Input                                            string
	Cursor                                           int
	CIDR, Message                                    string
	Cancel                                           context.CancelFunc
}
type App struct {
	Screen               tcell.Screen
	Store                Store
	Diagnostics          *Diagnostics
	Devices, Filtered    []Device
	Layout               LabLayout
	FolderForm           folderFormState
	Move                 moveState
	Selected             int
	searchCursor         int
	Query, Mode, Message string
	Error                bool
	Form                 formState
	View                 int // 0 Lab, -1 Discover, 1..N SSH tabs
	Sessions             []*Session
	Prefix               bool
	HelpOpen             bool
	HelpPage             int
	Pending              *action
	Busy, Opening        bool
	Animate              bool
	Angle                float64
	Reach                map[string]Reachability
	Scan                 scanState
	ctx                  context.Context
	cancel               context.CancelFunc
	messages             chan any
	wake                 chan struct{}
	sessionMarks         map[*Session]sessionMark
	pingCancel           context.CancelFunc
	keyGeneration        int
	keyPlan              *HostKeyPlan
	paste                bool
	pasteBuffer          strings.Builder
	pasteSession         *Session
	pasteTooLarge        bool
	pasteEnter           bool // the last pasted key was Enter, so an LF completes a CRLF
	clipboard            func() (string, error)
	writeClipboard       func(string) error
	selection            *terminalSelection
	pasteError           string
	mouseButtons         tcell.ButtonMask
	opener               func(Device, int, int, func(*Session)) (*Session, error)
	openingWork          sync.WaitGroup
	prepare              func(context.Context, Device) (HostKeyPlan, error)
	forget               func(context.Context, HostKeyPlan, ToolRunner) error
}

func NewApp(screen tcell.Screen, store Store, animate bool) (*App, error) {
	ctx, cancel := context.WithCancel(context.Background())
	a := &App{Screen: screen, Store: store, Mode: "list", Animate: animate, Angle: .35, Reach: map[string]Reachability{}, ctx: ctx, cancel: cancel, messages: make(chan any, 256), wake: make(chan struct{}, 1), sessionMarks: map[*Session]sessionMark{}, opener: OpenSession, prepare: PrepareHostKeyReset, forget: ForgetHostKey}
	a.clipboard = systemClipboard
	a.writeClipboard = systemClipboardWriter
	diagnostics, logErr := NewDiagnostics(store.Directory)
	a.Diagnostics = diagnostics
	diagnostics.Started()
	a.opener = func(device Device, w, h int, notify func(*Session)) (*Session, error) {
		return openSession(device, w, h, notify, diagnostics)
	}
	if logErr != nil {
		a.Message = "Logs unavailable: " + safe(logErr.Error())
		a.Error = true
	}
	a.Scan.Ranges = LocalRanges()
	if err := store.Migrate(); err != nil {
		cancel()
		return nil, err
	}
	if err := a.refresh(); err != nil {
		cancel()
		return nil, err
	}
	return a, nil
}
func (a *App) refresh() error {
	devices, layout, err := a.Store.ReadAll()
	if err != nil {
		return err
	}
	a.Devices, a.Layout = devices, layout
	known := make(map[string]bool, len(devices))
	for _, device := range devices {
		known[device.ID] = true
	}
	for id := range a.Reach {
		if !known[id] {
			delete(a.Reach, id)
		}
	}
	a.Filtered = layout.search(devices, a.Query)
	a.Selected = max(0, min(a.Selected, len(a.labRows())-1))
	return nil
}
func (a *App) selected() (Device, bool) {
	rows := a.labRows()
	if a.Selected < 0 || a.Selected >= len(rows) || rows[a.Selected].IsFolder {
		return Device{}, false
	}
	return rows[a.Selected].Device, true
}
func (a *App) active() *Session {
	if a.View > 0 && a.View <= len(a.Sessions) {
		return a.Sessions[a.View-1]
	}
	return nil
}
func (a *App) post(message any) {
	select {
	case a.messages <- message:
	case <-a.ctx.Done():
	}
}
func (a *App) notify(_ *Session) {
	// The session owns its latest state. Coalesce wakeups, not session identities:
	// a busy tab must not crowd another tab's exit notification out of the queue.
	select {
	case a.wake <- struct{}{}:
	default:
	}
}
func (a *App) running() int {
	count := 0
	for _, s := range a.Sessions {
		s.mu.Lock()
		if !s.Exited {
			count++
		}
		s.mu.Unlock()
	}
	return count
}
func (a *App) setMessage(err error, text string) {
	a.Error = err != nil
	if err != nil {
		a.Message = safe(err.Error())
		a.Diagnostics.Event("app.error", map[string]any{"error": err.Error()})
	} else {
		a.Message = text
	}
}
func (a *App) Stop() { a.cancel() }
func (a *App) Close() {
	a.cancel()
	a.selection = nil
	a.openingWork.Wait()
	// A connection may finish just as the event loop stops. Reclaim any queued
	// session whose ownership was never transferred to the tabs.
drain:
	for {
		select {
		case message := <-a.messages:
			if opened, ok := message.(openedSession); ok && opened.Session != nil {
				opened.Session.Close()
			}
		default:
			break drain
		}
	}
	if a.pingCancel != nil {
		a.pingCancel()
	}
	if a.Scan.Cancel != nil {
		a.Scan.Cancel()
	}
	for _, s := range a.Sessions {
		s.Close()
	}
	a.Diagnostics.Event("app.stop", nil)
}
func (a *App) Run() error {
	if err := a.Screen.Init(); err != nil {
		a.Diagnostics.Event("terminal.init_error", map[string]any{"error": err.Error()})
		a.Close()
		return fmt.Errorf("interactive terminal required: %w", err)
	}
	defer a.Screen.Fini()
	defer a.Close()
	a.Screen.EnablePaste()
	// Report motion only while dragging, plus button and wheel events.
	a.Screen.EnableMouse(tcell.MouseDragEvents)
	a.Screen.SetStyle(baseStyle)
	a.Screen.Clear()
	control, err := StartControl(a.Store.Directory, a.Stop)
	if err != nil {
		a.Diagnostics.Event("control.start_error", map[string]any{"error": err.Error()})
		return err
	}
	defer control.Close()
	events := make(chan tcell.Event, 64)
	go func() {
		for {
			event := a.Screen.PollEvent()
			if event == nil {
				return
			}
			select {
			case events <- event:
			case <-a.ctx.Done():
				return
			}
		}
	}()
	pingTimer := time.NewTicker(time.Minute)
	defer pingTimer.Stop()
	animation := time.NewTicker(100 * time.Millisecond)
	animation.Stop()
	defer animation.Stop()
	var animationTick <-chan time.Time
	renderTimer := time.NewTimer(time.Hour)
	renderTimer.Stop()
	defer renderTimer.Stop()
	var render <-chan time.Time
	dirty := false
	drawSoon := func() {
		dirty = true
		if render == nil {
			renderTimer.Reset(16 * time.Millisecond)
			render = renderTimer.C
		}
	}
	a.startPing()
	a.Draw()
	for {
		animate := a.Animate && a.View == 0 && a.Mode == "list" && !a.HelpOpen && a.Pending == nil
		if animate && animationTick == nil {
			animation.Reset(100 * time.Millisecond)
			animationTick = animation.C
		} else if !animate && animationTick != nil {
			animation.Stop()
			animationTick = nil
		}
		select {
		case <-a.ctx.Done():
			return nil
		case event := <-events:
			switch event := event.(type) {
			case *tcell.EventKey:
				a.HandleKey(event)
			case *tcell.EventMouse:
				a.HandleMouse(event)
			case *tcell.EventResize:
				a.selection = nil
				w, h := a.Screen.Size()
				for _, s := range a.Sessions {
					s.Resize(max(1, w), max(1, h-2))
				}
				a.Screen.Sync()
			case *tcell.EventPaste:
				a.handlePaste(event.Start())
			}
			drawSoon()
		case message := <-a.messages:
			a.handleMessage(message)
			drawSoon()
		case <-a.wake:
			for _, s := range a.Sessions {
				if a.sessionChanged(s) {
					drawSoon()
				}
			}
		case <-pingTimer.C:
			a.startPing()
		case <-animationTick:
			a.Angle += .012
			drawSoon()
		case <-render:
			render = nil
			if dirty {
				a.Draw()
				dirty = false
			}
		}
	}
}
func (a *App) sessionChanged(s *Session) bool {
	// Output and exit notifications can arrive after a tab has been closed.
	if !slices.Contains(a.Sessions, s) {
		return false
	}
	s.mu.Lock()
	mark := sessionMark{s.Unread, s.Exited, s.Failure}
	s.mu.Unlock()
	previous, known := a.sessionMarks[s]
	changed := !known || previous != mark || a.active() == s && mark.Unread
	a.sessionMarks[s] = mark
	return changed
}

const maxPasteBytes = 1 << 20

func (a *App) handlePaste(start bool) {
	if start {
		a.selection = nil
		a.paste = true
		a.pasteSession = a.active()
		a.pasteBuffer.Reset()
		a.pasteTooLarge = false
		a.pasteEnter = false
		return
	}
	if !a.paste {
		return
	}
	a.paste = false
	text := a.pasteBuffer.String()
	a.pasteBuffer.Reset()
	session := a.pasteSession
	a.pasteSession = nil
	if a.Pending != nil || a.Busy || a.HelpOpen {
		return
	}
	if a.pasteTooLarge {
		a.pasteError = "Paste too large (maximum 1 MiB); nothing pasted."
		return
	}
	if session != nil {
		if slices.Contains(a.Sessions, session) {
			session.Paste(text)
		}
		return
	}
	// Pasted newlines and tabs belong to the field, never to menu navigation or
	// confirmation shortcuts. Ignore pastes when no text field is being edited.
	if a.active() != nil {
		return
	}
	for _, r := range strings.ReplaceAll(text, "\r\n", "\n") {
		if r == '\r' || r == '\n' || r == '\t' {
			r = ' '
		}
		event := tcell.NewEventKey(tcell.KeyRune, r, tcell.ModNone)
		switch {
		case a.View == -1 && a.Scan.Editing:
			editText(&a.Scan.Input, &a.Scan.Cursor, event, 20)
		case a.View == 0 && a.Mode == "form":
			a.formKey(event)
		case a.View == 0 && a.Mode == "folder":
			editText(&a.FolderForm.Name, &a.FolderForm.Cursor, event, 60)
		case a.View == 0 && a.Mode == "search":
			editText(&a.Query, &a.searchCursor, event, 100)
		}
	}
	if a.View == 0 && a.Mode == "search" {
		a.Filtered = a.Layout.search(a.Devices, a.Query)
		a.Selected = 0
	}
}
func (a *App) startPing() {
	if a.pingCancel != nil {
		a.pingCancel()
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.pingCancel = cancel
	devices := append([]Device(nil), a.Devices...)
	for _, d := range devices {
		previous := a.Reach[d.ID]
		if previous.Host != d.Host || previous.Status == "" {
			a.Reach[d.ID] = Reachability{ID: d.ID, Host: d.Host, Status: "checking"}
		}
	}
	go PingDevices(ctx, devices, func(r Reachability) { a.post(r) })
}
func (a *App) startScan() {
	s := &a.Scan
	if s.RangeIndex >= len(s.Ranges) {
		s.Message = "Press c to enter an IPv4 subnet (/24 to /32)."
		return
	}
	if s.Cancel != nil {
		s.Cancel()
	}
	s.Generation++
	ctx, cancel := context.WithCancel(a.ctx)
	s.Cancel = cancel
	s.Running = true
	s.HasRun = true
	s.Results = nil
	s.Selected = 0
	s.Checked = 0
	s.Message = ""
	s.CIDR = s.Ranges[s.RangeIndex].CIDR
	_, hosts, err := SubnetHosts(s.CIDR)
	if err != nil {
		s.Message = err.Error()
		s.Running = false
		return
	}
	s.Total = len(hosts)
	go Scan(ctx, s.CIDR, s.Generation, nil, func(update ScanUpdate) { a.post(update) })
}
func (a *App) activate(view int) {
	a.selection = nil
	if a.Mode == "fingerprint" && a.Pending == nil {
		a.Mode = "list"
		a.keyGeneration++
	}
	a.View = view
	if view == -1 && !a.Scan.HasRun && len(a.Scan.Ranges) > 0 {
		a.startScan()
	}
}
func (a *App) cycle(direction int) {
	tabs := []int{0, -1}
	for i := range a.Sessions {
		tabs = append(tabs, i+1)
	}
	index := 0
	for i, v := range tabs {
		if v == a.View {
			index = i
		}
	}
	a.activate(tabs[(index+direction+len(tabs))%len(tabs)])
}
func (a *App) closeSession(target *Session) {
	if a.selection != nil && a.selection.session == target {
		a.selection = nil
	}
	for i, s := range a.Sessions {
		if s == target {
			s.Close()
			// Delete clears the removed slot so the backing array cannot retain
			// a closed session's emulator and scrollback until another tab opens.
			a.Sessions = slices.Delete(a.Sessions, i, i+1)
			if a.View == i+1 {
				a.View = 0
			} else if a.View > i+1 {
				a.View--
			}
			delete(a.sessionMarks, s)
			return
		}
	}
}
func (a *App) quit() {
	if a.running() > 0 {
		a.Pending = &action{Kind: "quit"}
	} else {
		a.Stop()
	}
}
func (a *App) handleMessage(message any) {
	switch m := message.(type) {
	case Reachability:
		for _, d := range a.Devices {
			if d.ID == m.ID && d.Host == m.Host {
				a.Reach[d.ID] = m
			}
		}
	case ScanUpdate:
		if m.Generation != a.Scan.Generation {
			return
		}
		a.Scan.Checked = m.Checked
		a.Scan.Total = m.Total
		if m.Found != nil {
			selected := ""
			if a.Scan.Selected < len(a.Scan.Results) {
				selected = a.Scan.Results[a.Scan.Selected].Host
			}
			a.Scan.Results = append(a.Scan.Results, *m.Found)
			SortFound(a.Scan.Results)
			if selected != "" {
				for i, f := range a.Scan.Results {
					if f.Host == selected {
						a.Scan.Selected = i
					}
				}
			}
		}
		if m.Done {
			a.Scan.Running = false
		}
		if m.Err != nil {
			a.Scan.Message = m.Err.Error()
		}
	case openedSession:
		a.Opening = false
		if m.Err != nil {
			a.setMessage(m.Err, "")
			return
		}
		a.Sessions = append(a.Sessions, m.Session)
		a.setMessage(nil, "")
		a.activate(len(a.Sessions))
		w, h := a.Screen.Size()
		m.Session.Resize(max(1, w), max(1, h-2))
	case preparedKey:
		if m.Generation != a.keyGeneration || a.Mode != "fingerprint" || a.View != 0 {
			return
		}
		if m.Err != nil {
			a.Mode = "list"
			a.setMessage(m.Err, "")
			return
		}
		if len(m.Plan.Files) == 0 {
			a.Mode = "list"
			a.Message = "No matching saved fingerprint in user known_hosts files."
			return
		}
		a.keyPlan = &m.Plan
		a.Pending = &action{Kind: "forget", Plan: m.Plan}
	case resetKey:
		a.Busy = false
		a.Mode = "list"
		a.setMessage(m.Err, "Forgot "+m.Target+". Reconnect to verify its new fingerprint.")
	}
}
func (a *App) HandleMouse(event *tcell.EventMouse) {
	buttons := event.Buttons()
	previous := a.mouseButtons
	rightPress := buttons&tcell.ButtonSecondary != 0 && previous&tcell.ButtonSecondary == 0
	a.mouseButtons = buttons
	if a.paste || a.Busy || a.Pending != nil || a.Prefix || a.HelpOpen {
		a.selection = nil
		return
	}
	if a.selectionMouse(event, previous) {
		return
	}
	x, y := event.Position()
	w, h := a.Screen.Size()
	if x < 0 || x >= w || y < 1 || y >= h-1 {
		return
	}
	if rightPress {
		a.pasteClipboard()
		return
	}
	delta := 0
	switch event.Buttons() & (tcell.WheelUp | tcell.WheelDown) {
	case tcell.WheelUp:
		delta = -3
	case tcell.WheelDown:
		delta = 3
	default:
		return
	}
	if s := a.active(); s != nil {
		s.ScrollWheel(event)
	} else if w >= 64 && h >= 24 {
		if a.View == -1 && !a.Scan.Editing {
			a.Scan.Selected = max(0, min(len(a.Scan.Results)-1, a.Scan.Selected+delta))
		} else if a.View == 0 && a.Mode == "list" {
			a.Selected = max(0, min(len(a.labRows())-1, a.Selected+delta))
		}
	}
}
func (a *App) pasteClipboard() {
	if a.clipboard == nil || a.selection != nil {
		return
	}
	if s := a.active(); s != nil {
		s.mu.Lock()
		inactive := s.Exited || s.closed
		s.mu.Unlock()
		if inactive {
			return
		}
	} else {
		w, h := a.Screen.Size()
		editing := a.View == -1 && a.Scan.Editing || a.View == 0 && (a.Mode == "form" || a.Mode == "search" || a.Mode == "folder")
		if w < 64 || h < 24 || !editing {
			return
		}
	}
	text, err := a.clipboard()
	a.pasteError = ""
	if err != nil {
		a.pasteError = "Cannot paste: " + safe(err.Error())
		return
	}
	if text == "" {
		return
	}
	// Reuse bracketed paste routing so clipboard text cannot invoke shortcuts,
	// confirm dialogs, or save forms. Never log clipboard contents.
	a.handlePaste(true)
	if len(text) > maxPasteBytes {
		a.pasteTooLarge = true
	} else {
		a.pasteBuffer.WriteString(text)
	}
	a.handlePaste(false)
}

// shortcutRune returns the typed character for matching letter shortcuts, and
// zero for other keys. tcell also gives Ctrl+letter keys the letter as a rune.
func shortcutRune(event *tcell.EventKey) rune {
	if event.Key() != tcell.KeyRune || event.Modifiers()&tcell.ModCtrl != 0 {
		return 0
	}
	return event.Rune()
}
func (a *App) HandleKey(event *tcell.EventKey) {
	a.pasteError = ""
	key, r := event.Key(), shortcutRune(event)
	if a.selection != nil {
		a.selection = nil
		if key == tcell.KeyEscape && event.Modifiers() == tcell.ModNone {
			return
		}
	}
	if a.paste {
		if a.pasteTooLarge {
			return
		}
		afterEnter := a.pasteEnter
		a.pasteEnter = false
		// A pasted LF is Ctrl+J, but Windows ConPTY reports it as Ctrl+Enter
		// and some consoles as the raw code.
		if key == tcell.KeyLF || key == tcell.KeyEnter && event.Modifiers()&tcell.ModCtrl != 0 {
			key = tcell.KeyCtrlJ
		}
		switch key {
		case tcell.KeyRune:
			r = event.Rune()
		case tcell.KeyEnter:
			a.pasteEnter = true
			r = '\n'
		case tcell.KeyCtrlJ:
			if afterEnter {
				return
			}
			r = '\n'
		case tcell.KeyTAB:
			r = '\t'
		default:
			return
		}
		size := utf8.RuneLen(r)
		if size < 0 {
			size = utf8.RuneLen(utf8.RuneError)
		}
		if a.pasteBuffer.Len()+size > maxPasteBytes {
			a.pasteTooLarge = true
			a.pasteBuffer.Reset()
			return
		}
		a.pasteBuffer.WriteRune(r)
		return
	}
	if a.HelpOpen {
		a.helpKey(event)
		return
	}
	if a.Busy {
		return
	}
	if a.Pending != nil {
		pending := a.Pending
		if r == 'y' || r == 'Y' {
			a.Pending = nil
			switch pending.Kind {
			case "quit":
				a.Stop()
			case "close":
				a.closeSession(pending.Session)
			case "delete":
				err := a.Store.Remove(pending.Device.ID)
				a.Mode = "list"
				if err == nil {
					err = a.refresh()
					a.startPing()
				}
				a.setMessage(err, "Removed "+pending.Device.Name+".")
			case "delete-folder":
				err := a.Store.DeleteFolder(pending.Folder.ID)
				if err == nil {
					err = a.refresh()
				}
				a.setMessage(err, "Folder deleted; devices and subfolders kept.")
			case "forget":
				a.Busy = true
				go func() { err := a.forget(a.ctx, pending.Plan, nil); a.post(resetKey{pending.Plan.Target, err}) }()
			}
		} else if r == 'n' || r == 'N' || key == tcell.KeyEscape || key == tcell.KeyCtrlC {
			a.Pending = nil
			if pending.Kind == "forget" {
				a.Mode = "list"
			}
		}
		return
	}
	if a.Prefix {
		a.Prefix = false
		switch {
		case r == 'n' || key == tcell.KeyTAB:
			a.cycle(1)
		case r == 'p' || key == tcell.KeyBacktab:
			a.cycle(-1)
		case r == 'h' || r == '0':
			a.activate(0)
		case r == 'd' || r == 'D':
			a.activate(-1)
		case r == '?':
			a.openHelp()
		case r >= '1' && r <= '9':
			index := int(r - '0')
			if index <= len(a.Sessions) {
				a.activate(index)
			}
		case r == 'x':
			if s := a.active(); s != nil {
				s.mu.Lock()
				exited := s.Exited
				s.mu.Unlock()
				if exited {
					a.closeSession(s)
				} else {
					a.Pending = &action{Kind: "close", Session: s}
				}
			}
		case key == tcell.KeyUp:
			if s := a.active(); s != nil {
				s.ScrollLines(1)
			}
		case key == tcell.KeyDown:
			if s := a.active(); s != nil {
				s.ScrollLines(-1)
			}
		case r == 'u' || key == tcell.KeyPgUp:
			if s := a.active(); s != nil {
				s.Scroll(1)
			}
		case key == tcell.KeyPgDn:
			if s := a.active(); s != nil {
				s.Scroll(-1)
			}
		case r == 'b' || key == tcell.KeyCtrlB:
			if s := a.active(); s != nil {
				s.SendLiteral("\x02")
			}
		}
		return
	}
	if key == tcell.KeyCtrlB {
		a.Prefix = true
		return
	}
	if key == tcell.KeyF6 {
		direction := 1
		if event.Modifiers()&tcell.ModShift != 0 {
			direction = -1
		}
		a.cycle(direction)
		return
	}
	if s := a.active(); s != nil {
		if key == tcell.KeyF7 && event.Modifiers() == tcell.ModNone {
			s.ToggleRemoteKeys()
			return
		}
		s.SendKey(event)
		return
	}
	if key == tcell.KeyCtrlC {
		a.quit()
		return
	}
	w, h := a.Screen.Size()
	if w < 64 || h < 24 {
		if r == 'q' {
			a.quit()
		}
		return
	}
	if a.View == -1 {
		a.discoveryKey(event)
		return
	}
	if a.labModeKey(event) {
		return
	}
	if key == tcell.KeyEscape {
		a.Mode = "list"
		a.Query = ""
		a.Message = ""
		a.keyGeneration++
		a.setMessage(a.refresh(), "")
		return
	}
	if a.Mode == "form" {
		a.formKey(event)
		return
	}
	if a.Mode == "search" {
		if key == tcell.KeyEnter {
			a.Mode = "list"
		} else {
			editText(&a.Query, &a.searchCursor, event, 100)
			a.Filtered = a.Layout.search(a.Devices, a.Query)
			a.Selected = 0
		}
		return
	}
	d, hasDevice := a.selected()
	if (a.Mode == "list" || a.Mode == "details") && r == 'f' && hasDevice {
		a.Mode = "fingerprint"
		a.keyPlan = nil
		a.Message = ""
		a.keyGeneration++
		generation := a.keyGeneration
		go func() { plan, err := a.prepare(a.ctx, d); a.post(preparedKey{generation, plan, err}) }()
		return
	}
	if a.Mode != "list" {
		return
	}
	a.Message = ""
	a.Error = false
	folder, hasFolder := a.selectedFolder()
	switch {
	case r == 'F':
		parent := ""
		if hasFolder {
			parent = folder.ID
		}
		a.beginFolder(Folder{ParentID: parent})
	case key == tcell.KeyCtrlF:
		a.beginFolder(Folder{})
	case r == 'M' && hasDevice:
		a.beginMove(d.ID, false)
	case r == 'M' && hasFolder:
		a.Mode = "move"
		a.Move = moveState{FolderID: folder.ID}
	case key == tcell.KeyRight && hasDevice:
		a.beginMove(d.ID, true)
	case event.Modifiers() == tcell.ModAlt && (key == tcell.KeyUp || key == tcell.KeyDown) && (hasDevice || hasFolder):
		direction := -1
		if key == tcell.KeyDown {
			direction = 1
		}
		if hasFolder {
			a.moveFolder(folder.ID, direction)
		} else {
			a.moveDevice(d.ID, direction)
		}
	case hasFolder && (key == tcell.KeyEnter || key == tcell.KeyLeft || key == tcell.KeyRight || r == ' '):
		collapsed := !folder.Collapsed
		if key == tcell.KeyLeft {
			collapsed = true
		} else if key == tcell.KeyRight {
			collapsed = false
		}
		a.collapseFolder(folder, collapsed)
	case hasDevice && key == tcell.KeyLeft && a.Layout.DeviceFolders[d.ID] != "" && a.Query == "":
		if parent, err := a.Layout.folder(a.Layout.DeviceFolders[d.ID]); err == nil {
			a.collapseFolder(*parent, true)
		}
	case r == 'e' && hasFolder:
		a.beginFolder(folder)
	case key == tcell.KeyDelete && hasFolder:
		a.Pending = &action{Kind: "delete-folder", Folder: folder}
	case r == 'q':
		a.quit()
	case r == 'm':
		a.Animate = !a.Animate
	case key == tcell.KeyDown || r == 'j':
		a.Selected = min(len(a.labRows())-1, a.Selected+1)
	case key == tcell.KeyUp || r == 'k':
		a.Selected = max(0, a.Selected-1)
	case r == '/':
		a.Mode = "search"
		a.searchCursor = len([]rune(a.Query))
	case r == '?':
		a.openHelp()
	case r == 'r':
		a.setMessage(a.refresh(), "")
		a.startPing()
	case r == 'p':
		a.startPing()
	case r == 'd' || r == 'D':
		a.activate(-1)
	case r == 'a':
		a.beginForm(Device{Port: 22}, false)
	case r == 'e' && hasDevice:
		a.beginForm(d, true)
	case r == 'v' && hasDevice:
		a.Mode = "details"
	case key == tcell.KeyDelete && hasDevice:
		a.Pending = &action{Kind: "delete", Device: d}
	case key == tcell.KeyEnter && hasDevice:
		for i, s := range a.Sessions {
			s.mu.Lock()
			same := s.Device.ID == d.ID && !s.Exited
			s.mu.Unlock()
			if same {
				a.activate(i + 1)
				return
			}
		}
		if a.Opening {
			return
		}
		a.Opening = true
		a.Message = "Opening SSH..."
		a.openingWork.Add(1)
		go func() {
			defer a.openingWork.Done()
			s, err := a.opener(d, max(1, w), max(1, h-2), a.notify)
			if a.ctx.Err() != nil {
				if s != nil {
					s.Close()
				}
				return
			}
			select {
			case a.messages <- openedSession{s, err}:
			case <-a.ctx.Done():
				if s != nil {
					s.Close()
				}
			}
		}()
	}
	a.Selected = max(0, a.Selected)
}
func editText(text *string, cursor *int, event *tcell.EventKey, limit int) {
	chars := []rune(*text)
	*cursor = max(0, min(*cursor, len(chars)))
	switch event.Key() {
	case tcell.KeyLeft:
		*cursor = max(0, *cursor-1)
	case tcell.KeyRight:
		*cursor = min(len(chars), *cursor+1)
	case tcell.KeyHome:
		*cursor = 0
	case tcell.KeyEnd:
		*cursor = len(chars)
	case tcell.KeyBackspace, tcell.KeyBackspace2:
		if *cursor > 0 {
			chars = append(chars[:*cursor-1], chars[*cursor:]...)
			*cursor--
		}
	case tcell.KeyDelete:
		if *cursor < len(chars) {
			chars = append(chars[:*cursor], chars[*cursor+1:]...)
		}
	case tcell.KeyCtrlU:
		chars = nil
		*cursor = 0
	case tcell.KeyRune:
		r := event.Rune()
		if len(chars) < limit && !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r) && event.Modifiers()&(tcell.ModCtrl|tcell.ModAlt) == 0 {
			chars = append(chars, 0)
			copy(chars[*cursor+1:], chars[*cursor:])
			chars[*cursor] = r
			*cursor++
		}
	}
	*text = string(chars)
}
func (a *App) beginForm(d Device, edit bool) {
	folderID := a.Layout.DeviceFolders[d.ID]
	if !edit {
		if folder, ok := a.selectedFolder(); ok {
			folderID = folder.ID
		} else if selected, ok := a.selected(); ok {
			folderID = a.Layout.DeviceFolders[selected.ID]
		}
	}
	a.Mode = "form"
	a.Form = formState{Values: [5]string{d.Name, d.Host, d.Username, strconv.Itoa(d.Port), d.Description}, FolderID: folderID}
	if edit {
		a.Form.EditID, a.Form.UpdatedAt = d.ID, d.UpdatedAt
	}
	a.Form.Cursor = len([]rune(d.Name))
}
func (a *App) formKey(event *tcell.EventKey) {
	f := &a.Form
	a.Message = ""
	switch event.Key() {
	case tcell.KeyTAB, tcell.KeyDown:
		f.Field = (f.Field + 1) % 5
		f.Cursor = len([]rune(f.Values[f.Field]))
	case tcell.KeyBacktab, tcell.KeyUp:
		f.Field = (f.Field + 4) % 5
		f.Cursor = len([]rune(f.Values[f.Field]))
	case tcell.KeyEnter:
		port, err := strconv.Atoi(f.Values[3])
		if err != nil {
			a.setMessage(errors.New("SSH port must be a number"), "")
			return
		}
		device := Device{Name: f.Values[0], Host: f.Values[1], Username: f.Values[2], Port: port, Description: f.Values[4], UpdatedAt: f.UpdatedAt}
		var saved Device
		if f.EditID == "" {
			saved, err = a.Store.SaveInFolder(device, f.FolderID)
		} else {
			saved, err = a.Store.Save(device, f.EditID)
		}
		if err != nil {
			a.setMessage(err, "")
			return
		}
		a.Mode = "list"
		a.Query = ""
		if refreshErr := a.refresh(); err == nil {
			err = refreshErr
		}
		if err == nil {
			err = a.revealDevice(saved.ID)
		}
		a.startPing()
		a.setMessage(err, "Saved "+saved.Name+".")
	default:
		editText(&f.Values[f.Field], &f.Cursor, event, []int{60, 253, 64, 5, 240}[f.Field])
	}
}
func (a *App) discoveryKey(event *tcell.EventKey) {
	s := &a.Scan
	key, r := event.Key(), shortcutRune(event)
	if s.Editing {
		if key == tcell.KeyEscape {
			s.Editing = false
			s.Message = ""
		} else if key == tcell.KeyEnter {
			cidr, _, err := SubnetHosts(s.Input)
			if err != nil {
				s.Message = err.Error()
				return
			}
			index := -1
			for i, rangeItem := range s.Ranges {
				if rangeItem.CIDR == cidr {
					index = i
				}
			}
			if index < 0 {
				s.Ranges = append(s.Ranges, ScanRange{cidr, "Custom"})
				index = len(s.Ranges) - 1
			}
			s.RangeIndex = index
			s.Editing = false
			a.startScan()
		} else {
			editText(&s.Input, &s.Cursor, event, 20)
		}
		return
	}
	s.Message = ""
	switch {
	case key == tcell.KeyEscape:
		a.activate(0)
	case r == '?':
		a.openHelp()
	case r == 'q':
		a.quit()
	case r == 'r':
		a.startScan()
	case r == 'x':
		if s.Cancel != nil {
			s.Cancel()
		}
		s.Generation++
		s.Running = false
	case r == 'c':
		s.Editing = true
		s.Input = ""
		if s.RangeIndex < len(s.Ranges) {
			s.Input = s.Ranges[s.RangeIndex].CIDR
		}
		s.Cursor = len(s.Input)
	case key == tcell.KeyLeft || key == tcell.KeyRight:
		if len(s.Ranges) > 0 {
			delta := 1
			if key == tcell.KeyLeft {
				delta = -1
			}
			s.RangeIndex = (s.RangeIndex + delta + len(s.Ranges)) % len(s.Ranges)
		}
	case key == tcell.KeyUp || r == 'k':
		s.Selected = max(0, s.Selected-1)
	case key == tcell.KeyDown || r == 'j':
		s.Selected = max(0, min(len(s.Results)-1, s.Selected+1))
	case key == tcell.KeyEnter || r == 'a':
		if s.Selected >= len(s.Results) {
			return
		}
		found := s.Results[s.Selected]
		a.activate(0)
		a.Query = ""
		a.refresh()
		for _, d := range a.Devices {
			if d.Host == found.Host && d.Port == 22 {
				a.Mode = "list"
				a.setMessage(a.revealDevice(d.ID), "Selected saved device. Press Enter to connect.")
				return
			}
		}
		a.beginForm(Device{Name: "Device " + found.Host, Host: found.Host, Port: 22, Description: "Discovered open port 22"}, false)
		if found.Confirmed {
			a.Form.Values[4] = "Discovered SSH device"
		}
		a.Form.Field = 2
		a.Form.Cursor = 0
	}
}
