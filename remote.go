package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The remote control: an open web page (the "screen") shows a code, a phone joins with it and
// sends commands. The screen listens on one long response (server-sent events); a phone asks for
// the screen's state and gets the answer when it changes. Everything is in memory only.

const (
	remoteWait    = 10 * time.Second // how long a phone's question for news stays open
	remotePhone   = 15 * time.Second // a phone that has not asked for so long has left
	remoteScreen  = 2 * time.Minute  // a screen that went away may come back with its code
	remoteBeat    = 5 * time.Second
	remoteMaxBody = 8 << 10
	remoteMaxOpen = 100 // screens at a time
)

type phoneInfo struct {
	name string
	seen time.Time
}

type screenInfo struct {
	code, key string
	state     json.RawMessage
	stateAt   time.Time
	version   int64
	changed   chan struct{} // closed when the state changes
	stream    chan string   // events to the open page; nil while there is none
	lostAt    time.Time
	phones    map[string]*phoneInfo
	shown     string // the phone names the page was told last
}

var (
	remoteMu sync.Mutex
	screens  = map[string]*screenInfo{}
)

func randomDigits() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%06d", n)
}

// All methods and helpers below, up to the handlers, need remoteMu.

func (s *screenInfo) send(event string, data any) bool {
	if s.stream == nil {
		return false
	}
	b, _ := json.Marshal(data)
	select {
	case s.stream <- fmt.Sprintf("event: %s\ndata: %s\n\n", event, b):
		return true
	default: // the page does not read any more
		return false
	}
}

func (s *screenInfo) touch() {
	// Never repeats, also not after a restart of the server or with a new screen.
	s.version = max(s.version+1, time.Now().UnixMilli())
	close(s.changed)
	s.changed = make(chan struct{})
}

// tellPhones drops the phones that left and tells the page which ones are here, if that changed.
func (s *screenInfo) tellPhones() {
	names := []string{}
	for id, p := range s.phones {
		if time.Since(p.seen) > remotePhone {
			delete(s.phones, id)
			continue
		}
		names = append(names, p.name)
	}
	sort.Strings(names)
	b, _ := json.Marshal(names)
	if string(b) != s.shown && s.send("phones", names) {
		s.shown = string(b)
	}
}

func dropOldScreens() {
	for code, s := range screens {
		if s.stream == nil && time.Since(s.lostAt) > remoteScreen {
			delete(screens, code)
		}
	}
}

// openScreen gives a page its old screen back, or a new one. Nil when there are too many.
func openScreen(code, key string) *screenInfo {
	dropOldScreens()
	if s := screens[code]; s != nil && key != "" && s.key == key {
		if s.stream != nil { // a copied tab, or the page before a reload
			s.send("replaced", nil)
			close(s.stream)
			s.stream = nil
		}
		return s
	}
	if len(screens) >= remoteMaxOpen {
		return nil
	}
	// A page that comes back after a restart of the server keeps its code, so phones find it again.
	if _, err := strconv.Atoi(code); len(code) != 6 || err != nil || len(key) != 32 || screens[code] != nil {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		key = fmt.Sprintf("%x", b)
		for code = randomDigits(); screens[code] != nil; {
			code = randomDigits()
		}
	}
	s := &screenInfo{code: code, key: key, version: time.Now().UnixMilli(), changed: make(chan struct{}), phones: map[string]*phoneInfo{}}
	screens[code] = s
	return s
}

func handleRemoteScreen(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		handleRemoteReport(w, r)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming is not possible", 500)
		return
	}
	q := r.URL.Query()
	remoteMu.Lock()
	s := openScreen(q.Get("code"), q.Get("key"))
	if s == nil {
		remoteMu.Unlock()
		http.Error(w, "too many screens", 503)
		return
	}
	stream := make(chan string, 32)
	s.stream = stream
	s.shown = ""
	s.send("hello", map[string]string{"code": s.code, "key": s.key})
	s.tellPhones()
	s.touch()
	remoteMu.Unlock()

	defer func() {
		remoteMu.Lock()
		defer remoteMu.Unlock()
		if s.stream == stream {
			s.stream = nil
			s.lostAt = time.Now()
			s.touch()
		}
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	beat := time.NewTicker(remoteBeat)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg, open := <-stream:
			if !open {
				return
			}
			if _, err := io.WriteString(w, msg); err != nil {
				return
			}
		case <-beat.C:
			if _, err := io.WriteString(w, ": still here\n\n"); err != nil {
				return
			}
			remoteMu.Lock()
			if s.stream == stream {
				s.tellPhones()
			}
			remoteMu.Unlock()
		}
		fl.Flush()
	}
}

func readRemote(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, remoteMaxBody)).Decode(v); err != nil {
		http.Error(w, "bad request", 400)
		return false
	}
	return true
}

// handleRemoteReport takes what the page is doing now, or that it wants no remote any more.
func handleRemoteReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code  string          `json:"code"`
		Key   string          `json:"key"`
		State json.RawMessage `json:"state"`
		Bye   bool            `json:"bye"`
	}
	if !readRemote(w, r, &req) {
		return
	}
	remoteMu.Lock()
	defer remoteMu.Unlock()
	s := screens[req.Code]
	if s == nil || s.key != req.Key {
		http.Error(w, "no such screen", 404)
		return
	}
	if req.Bye {
		delete(screens, s.code)
		if s.stream != nil {
			close(s.stream)
			s.stream = nil
		}
	} else {
		s.state = req.State
		s.stateAt = time.Now()
	}
	s.touch()
	writeJSON(w, map[string]any{"ok": true})
}

func cleanPhoneName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if r := []rune(name); len(r) > 40 {
		name = string(r[:40])
	}
	if name == "" {
		return "Phone"
	}
	return name
}

// handleRemoteState tells a phone what the screen is doing. With the version the phone already
// has, the answer waits until there is a newer one.
func handleRemoteState(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	code, phone := q.Get("code"), q.Get("phone")
	have, _ := strconv.ParseInt(q.Get("v"), 10, 64)
	if phone == "" || len(phone) > 64 {
		http.Error(w, "bad request", 400)
		return
	}
	deadline := time.NewTimer(remoteWait)
	defer deadline.Stop()
	for first, late := true, false; ; first = false {
		remoteMu.Lock()
		dropOldScreens()
		s := screens[code]
		if s == nil {
			remoteMu.Unlock()
			http.Error(w, "no such screen", 404)
			return
		}
		if first {
			if s.phones[phone] == nil && len(s.phones) >= 20 {
				remoteMu.Unlock()
				http.Error(w, "too many phones", 503)
				return
			}
			s.phones[phone] = &phoneInfo{cleanPhoneName(q.Get("name")), time.Now()}
			s.tellPhones()
		}
		if s.version != have || late {
			out := map[string]any{"version": s.version, "online": s.stream != nil, "state": s.state, "ageMs": time.Since(s.stateAt).Milliseconds()}
			if s.state == nil {
				out["ageMs"] = 0
			}
			remoteMu.Unlock()
			writeJSON(w, out)
			return
		}
		changed := s.changed
		remoteMu.Unlock()
		select {
		case <-changed:
		case <-deadline.C:
			late = true
		case <-r.Context().Done():
			return
		}
	}
}

var remoteCommands = map[string]bool{
	"open": true, "toggle": true, "seek": true, "jump": true, "prev": true, "next": true, "skip": true,
	"volume": true, "mute": true, "rate": true, "full": true, "close": true,
}

// handleRemoteCommand passes a phone's command on to the page.
func handleRemoteCommand(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code  string  `json:"code"`
		Do    string  `json:"do"`
		Value float64 `json:"value"` // seconds for seek and jump, 0 to 1 for volume
		ID    int     `json:"id"`    // open: the anime
		Ep    int     `json:"ep"`    // open: the episode
	}
	if !readRemote(w, r, &req) {
		return
	}
	if !remoteCommands[req.Do] || (req.Do == "open" && (req.ID <= 0 || req.Ep <= 0)) {
		http.Error(w, "unknown command", 400)
		return
	}
	remoteMu.Lock()
	defer remoteMu.Unlock()
	s := screens[req.Code]
	if s == nil {
		http.Error(w, "no such screen", 404)
		return
	}
	if !s.send("command", map[string]any{"do": req.Do, "value": req.Value, "id": req.ID, "ep": req.Ep}) {
		http.Error(w, "the web page does not answer", 409)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func handleRemoteLeave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code  string `json:"code"`
		Phone string `json:"phone"`
	}
	if !readRemote(w, r, &req) {
		return
	}
	remoteMu.Lock()
	defer remoteMu.Unlock()
	if s := screens[req.Code]; s != nil {
		delete(s.phones, req.Phone)
		s.tellPhones()
	}
	writeJSON(w, map[string]any{"ok": true})
}

func addRemoteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/remote/screen", handleRemoteScreen)
	mux.HandleFunc("/api/remote/state", handleRemoteState)
	mux.HandleFunc("/api/remote/command", handleRemoteCommand)
	mux.HandleFunc("/api/remote/leave", handleRemoteLeave)
}
