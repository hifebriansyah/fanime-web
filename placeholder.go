package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
)

// AnimeHeaven sometimes answers with this 15 second "watch on our site" clip
// instead of the episode, as a normal HTTP 200 MP4.
const (
	placeholderSize   = 2391446
	placeholderSHA256 = "9756bfbbfb785406e5d5499d9968e69276d7d7f67edb8fcec487de8489ee2794"
	errPlaceholder    = "provider sent a placeholder clip, not the episode"
)

// isPlaceholderClip compares the size first, so real episodes are never hashed.
func isPlaceholderClip(path string) bool {
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	if st.Size() < 5*1024*1024 {
		return true
	}
	if st.Size() != placeholderSize {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == placeholderSHA256
}
