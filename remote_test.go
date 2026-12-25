package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

type testScreen struct {
	t      *testing.T
	body   io.ReadCloser
	lines  *bufio.Reader
	code   string
	key    string
	server string
}

// next returns the data of the next event, which must have this name.
func (s *testScreen) next(name string) string {
	s.t.Helper()
	got := ""
	for {
		line, err := s.lines.ReadString('\n')
		if err != nil {
			s.t.Fatalf("waiting for %s: %v", name, err)
		}
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			got = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "data: "); ok {
			if got != name {
				s.t.Fatalf("got event %s (%s), want %s", got, v, name)
			}
			return strings.TrimSpace(v)
		}
	}
}

func newScreen(t *testing.T, server, query string) *testScreen {
	t.Helper()
	res, err := http.Get(server + "/api/remote/screen" + query)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	s := &testScreen{t: t, body: res.Body, lines: bufio.NewReader(res.Body), server: server}
	var hello struct{ Code, Key string }
	if err := json.Unmarshal([]byte(s.next("hello")), &hello); err != nil {
		t.Fatal(err)
	}
	s.code, s.key = hello.Code, hello.Key
	return s
}

func post(t *testing.T, url, body string) int {
	t.Helper()
	res, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

type answer struct {
	Version int64
	Online  bool
	State   struct{ Title string }
}

func ask(t *testing.T, server, code, more string) (int, answer) {
	t.Helper()
	res, err := http.Get(server + "/api/remote/state?phone=p1&name=Redmi&code=" + code + more)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var a answer
	_ = json.NewDecoder(res.Body).Decode(&a)
	return res.StatusCode, a
}

func remoteServer(t *testing.T) string {
	mux := http.NewServeMux()
	addRemoteRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.CloseClientConnections)
	return srv.URL
}

func TestRemote(t *testing.T) {
	url := remoteServer(t)
	s := newScreen(t, url, "")
	s.next("phones") // nobody yet
	if len(s.code) != 6 {
		t.Fatalf("code %q", s.code)
	}
	if status, _ := ask(t, url, "nope", ""); status != 404 {
		t.Fatalf("wrong code: %d", status)
	}

	_, a := ask(t, url, s.code, "")
	if !a.Online {
		t.Fatal("the screen should be online")
	}
	if got := s.next("phones"); got != `["Redmi"]` {
		t.Fatalf("phones %s", got)
	}

	// a phone that is up to date waits for the next change
	go func() {
		time.Sleep(100 * time.Millisecond)
		post(t, url+"/api/remote/screen", `{"code":"`+s.code+`","key":"`+s.key+`","state":{"title":"Frieren"}}`)
	}()
	start := time.Now()
	_, b := ask(t, url, s.code, "&v="+strconv.FormatInt(a.Version, 10))
	if b.State.Title != "Frieren" || time.Since(start) < 90*time.Millisecond {
		t.Fatalf("%+v after %v", b, time.Since(start))
	}

	if c := post(t, url+"/api/remote/command", `{"code":"`+s.code+`","do":"jump","value":-10}`); c != 200 {
		t.Fatal(c)
	}
	if got := s.next("command"); !strings.Contains(got, `"do":"jump"`) || !strings.Contains(got, `"value":-10`) {
		t.Fatal(got)
	}
	if c := post(t, url+"/api/remote/command", `{"code":"`+s.code+`","do":"rm"}`); c != 400 {
		t.Fatal(c)
	}
	if c := post(t, url+"/api/remote/screen", `{"code":"`+s.code+`","key":"x","bye":true}`); c != 404 {
		t.Fatal("a wrong key must not end the screen")
	}

	post(t, url+"/api/remote/leave", `{"code":"`+s.code+`","phone":"p1"}`)
	if got := s.next("phones"); got != `[]` {
		t.Fatal(got)
	}
	post(t, url+"/api/remote/screen", `{"code":"`+s.code+`","key":"`+s.key+`","bye":true}`)
	if status, _ := ask(t, url, s.code, ""); status != 404 {
		t.Fatal("the screen should be gone")
	}
}

func TestRemoteComesBack(t *testing.T) {
	url := remoteServer(t)
	s := newScreen(t, url, "")
	s.next("phones")
	same := "?code=" + s.code + "&key=" + s.key

	// the same page again (a reload or a copied tab) takes over
	again := newScreen(t, url, same)
	if again.code != s.code {
		t.Fatal("a reload must keep the code")
	}
	s.next("replaced")

	// a closed page: commands fail, the code stays for a while
	again.body.Close()
	for i := 0; ; i++ {
		if _, a := ask(t, url, s.code, ""); !a.Online {
			break
		} else if i > 50 {
			t.Fatal("still online")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if c := post(t, url+"/api/remote/command", `{"code":"`+s.code+`","do":"toggle"}`); c != 409 {
		t.Fatal(c)
	}

	// a guessed code without its key gets another screen
	if other := newScreen(t, url, "?code="+s.code+"&key="+strings.Repeat("0", 32)); other.code == s.code {
		t.Fatal("the code was taken over")
	}

	// after a restart of the server the page keeps its code
	remoteMu.Lock()
	delete(screens, s.code)
	remoteMu.Unlock()
	if back := newScreen(t, url, same); back.code != s.code {
		t.Fatal("the code should survive a restart")
	}
}
