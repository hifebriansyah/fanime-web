package main

import (
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"time"
)

// Below this nothing is played before it is complete: it is a placeholder clip (placeholder.go).
const minEpisodeSize = 5 * 1024 * 1024

// indexEnd says where the MP4's index ends. 0 means that it is not here yet, or comes
// after the video: then nothing can be played before the end of the download.
func indexEnd(f io.ReaderAt) int64 {
	var at int64
	for {
		var head [8]byte
		if _, err := f.ReadAt(head[:], at); err != nil {
			return 0
		}
		size := int64(binary.BigEndian.Uint32(head[:4]))
		switch kind := string(head[4:]); {
		case kind == "moov":
			return at + size
		case kind == "mdat", size < 8:
			return 0
		}
		at += size
	}
}

// growingFile reads an episode that is still being downloaded as if it were complete:
// it waits for the bytes that are not here yet.
type growingFile struct {
	f     *os.File // stays open when the download is renamed
	total int64
	at    int64
	going func() bool     // the download still runs
	gone  <-chan struct{} // the player has left
}

func (g *growingFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += g.at
	case io.SeekEnd:
		offset += g.total
	}
	if offset < 0 {
		return 0, errors.New("before the start of the file")
	}
	g.at = offset
	return g.at, nil
}

func (g *growingFile) Read(p []byte) (int, error) {
	if g.at >= g.total {
		return 0, io.EOF
	}
	for {
		going := g.going() // before reading, or the last bytes could be missed
		n, err := g.f.ReadAt(p, g.at)
		if n > 0 {
			g.at += int64(n)
			return n, nil
		}
		if err != nil && err != io.EOF {
			return 0, err
		}
		if !going {
			return 0, io.ErrUnexpectedEOF
		}
		select {
		case <-g.gone:
			return 0, errors.New("the player has left")
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// serveGrowing answers with the episode that is being downloaded, if it is this one.
func serveGrowing(w http.ResponseWriter, r *http.Request, mediaID, ep int, partPath string) bool {
	dlMu.RLock()
	job := activeJob
	ok := job != nil && job.MediaID == mediaID && job.Episode == ep && job.State == "downloading" && job.Playable
	var total int64
	if ok {
		total = job.TotalBytes
	}
	dlMu.RUnlock()
	if !ok {
		return false
	}
	f, err := os.Open(partPath)
	if err != nil {
		return false
	}
	defer f.Close()
	going := func() bool {
		dlMu.RLock()
		defer dlMu.RUnlock()
		return job.State == "downloading"
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	// Without a time: it changes with every byte, and the player would start again.
	http.ServeContent(w, r, "", time.Time{}, &growingFile{f: f, total: total, going: going, gone: r.Context().Done()})
	return true
}
