package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Images in a conversation, sent from the panel or dragged into a terminal,
// sit in its transcript as base64. Each is written once to the uploads folder,
// named by its content, so a page links to it instead of carrying it.

var (
	seenMu  sync.Mutex
	seenDir string
)

var seenNameRe = regexp.MustCompile(`^[0-9a-f]{32}\.(png|jpg|gif|webp)$`)

func setSeenDir(dir string) {
	seenMu.Lock()
	seenDir = dir
	seenMu.Unlock()
}

// seenImage is the URL of an inline image, empty when it cannot be shown.
func seenImage(mediaType, data string) string {
	seenMu.Lock()
	dir := seenDir
	seenMu.Unlock()
	ext := map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp"}[mediaType]
	if dir == "" || ext == "" || data == "" {
		return ""
	}
	// Its first and last 4 KB and its length name it: hashing all of a large
	// image on every read of the conversation costs more than it buys.
	key := data
	if len(data) > 16<<10 {
		key = data[:4<<10] + data[len(data)-4<<10:] + strconv.Itoa(len(data))
	}
	sum := sha256.Sum256([]byte(key))
	name := hex.EncodeToString(sum[:16]) + "." + ext
	path := filepath.Join(dir, name)
	if _, err := os.Stat(path); err != nil {
		b, err := base64.StdEncoding.DecodeString(data)
		if err != nil || os.MkdirAll(dir, 0o700) != nil {
			return ""
		}
		tmp := path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) != nil || os.Rename(tmp, path) != nil {
			_ = os.Remove(tmp)
			return ""
		}
	}
	return "/seen/" + name
}

func (s *Server) uiSeenImage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !seenNameRe.MatchString(name) || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	s.serveKept(w, r, filepath.Join("seen", name))
}
