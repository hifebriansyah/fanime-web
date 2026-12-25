package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIndexEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a")
	for data, want := range map[string]int64{
		"\x00\x00\x00\x08ftyp\x00\x00\x00\x10moov": 24,
		"\x00\x00\x00\x08ftyp\x00\x00\x00\x10mdat": 0,
		"\x00\x00\x00\x08ftyp\x00\x00":             0,
	} {
		os.WriteFile(path, []byte(data), 0o644)
		f, _ := os.Open(path)
		if got := indexEnd(f); got != want {
			t.Errorf("%q: got %d, want %d", data, got, want)
		}
		f.Close()
	}
}

func TestPlaysWhileDownloading(t *testing.T) {
	part := filepath.Join(t.TempDir(), "a.mp4.part")
	out, err := os.Create(part)
	if err != nil {
		t.Fatal(err)
	}
	out.WriteString("abc")
	job := &DownloadJob{MediaID: 7, Episode: 2, State: "downloading", TotalBytes: 8}
	setState := func(change func()) { dlMu.Lock(); change(); dlMu.Unlock() }
	setState(func() { activeJob = job })
	defer setState(func() { activeJob = nil })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !serveGrowing(w, r, 7, 2, part) {
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	get := func(wanted string) (int, string, error) {
		req, _ := http.NewRequest("GET", server.URL, nil)
		if wanted != "" {
			req.Header.Set("Range", wanted)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), err
	}

	if code, _, _ := get(""); code != 404 {
		t.Errorf("not playable yet, but answered %d", code)
	}
	setState(func() { job.Playable = true })
	if code, body, _ := get("bytes=1-2"); code != 206 || body != "bc" {
		t.Errorf("got %d %q", code, body)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		out.WriteString("defgh")
		os.Rename(part, part+".done")
		setState(func() { job.State = "done" })
	}()
	if code, body, err := get(""); code != 200 || body != "abcdefgh" || err != nil {
		t.Errorf("got %d %q %v", code, body, err)
	}
}

func TestStopsWhenTheDownloadFails(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "a"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString("abc")
	g := &growingFile{f: f, total: 8, going: func() bool { return false }}
	if got, err := io.ReadAll(g); string(got) != "abc" || err != io.ErrUnexpectedEOF {
		t.Errorf("got %q %v", got, err)
	}
}
