package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Files the operator attaches to a message for an agent, such as screenshots,
// are kept by the server in its own folder, never in a worktree: an agent
// reads them by path, and one iwork runs itself gets an image as an image.

const (
	maxUpload      = 20 << 20
	maxAttached    = 10
	uploadsKeepFor = 30 * 24 * time.Hour
)

var uploadNameRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// imageTypes are the files sent to an agent as images, by extension.
var imageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

func imageType(path string) string { return imageTypes[strings.ToLower(filepath.Ext(path))] }

// imageExt are the image types by what the bytes say they are.
var imageExt = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

// maxSessionUploads bounds what one session's files may take on disk.
const maxSessionUploads = 200 << 20

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// uiUpload keeps one file for a session's next message and answers where it is.
func (s *Server) uiUpload(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator attaches files, from the panel.", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	if s.config.UploadDir == "" || !s.store.SessionExists(r.Context(), id) || strings.ContainsAny(id, "/.") {
		http.Error(w, "No such session here.", http.StatusNotFound)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+1<<20)
	f, h, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "A file of at most 20 MB.", http.StatusBadRequest)
		return
	}
	defer f.Close()
	dir := filepath.Join(s.config.UploadDir, id)
	if err := privateDir(s.config.UploadDir); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if dirSize(dir) > maxSessionUploads {
		http.Error(w, "This session has 200 MB of files already; they are removed after 30 days.", http.StatusRequestEntityTooLarge)
		return
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	name := strings.Trim(uploadNameRe.ReplaceAllString(filepath.Base(h.Filename), "-"), "-.")
	if name == "" {
		name = "file"
	}
	if len(name) > 80 {
		name = name[len(name)-80:]
	}
	path := filepath.Join(dir, hex.EncodeToString(rnd[:])+"-"+name)
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	n, err := io.Copy(out, io.LimitReader(f, maxUpload+1))
	if e := out.Close(); err == nil {
		err = e
	}
	if err != nil || n > maxUpload {
		_ = os.Remove(path)
		http.Error(w, "A file of at most 20 MB.", http.StatusBadRequest)
		return
	}
	t, _, _ := sendableImage(path)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"path": path, "name": h.Filename, "url": "/uploads/" + id + "/" + filepath.Base(path), "image": t != ""})
}

// attached checks the files a message names: kept by this server for this
// session, and no link.
func (s *Server) attached(session string, paths []string) ([]string, error) {
	if len(paths) > maxAttached {
		return nil, fmt.Errorf("at most %d files with one message", maxAttached)
	}
	var out []string
	for _, p := range paths {
		p = filepath.Clean(strings.TrimSpace(p))
		if p == "." {
			continue
		}
		fi, err := os.Lstat(p)
		dir := filepath.Join(s.config.UploadDir, session)
		real, rerr := filepath.EvalSymlinks(p)
		if s.config.UploadDir == "" || strings.ContainsAny(session, "/.") || filepath.Dir(p) != dir || err != nil || !fi.Mode().IsRegular() || rerr != nil || filepath.Dir(real) != mustReal(dir) {
			return nil, errors.New("an attached file is gone; attach it again")
		}
		out = append(out, p)
	}
	return out, nil
}

// uiUploaded shows a file kept for a session, an image in place.
func (s *Server) uiUploaded(w http.ResponseWriter, r *http.Request) {
	s.serveKept(w, r, filepath.Join(r.PathValue("id"), r.PathValue("name")))
}

func (s *Server) serveKept(w http.ResponseWriter, r *http.Request, rel string) {
	path := filepath.Join(s.config.UploadDir, rel)
	if s.config.UploadDir == "" || strings.Contains(rel, "..") || !within(s.config.UploadDir, path) {
		http.NotFound(w, r)
		return
	}
	if t := imageType(path); t != "" {
		w.Header().Set("Content-Type", t)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFile(w, r, path)
}

func mustReal(dir string) string {
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	return r
}

// forgetUploads removes what was attached longer ago than uploadsKeepFor,
// and the folders that leaves empty.
func (s *Server) forgetUploads(now time.Time) {
	if s.config.UploadDir == "" {
		return
	}
	_ = filepath.WalkDir(s.config.UploadDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > uploadsKeepFor {
			_ = os.Remove(p)
		}
		return nil
	})
	dirs, _ := os.ReadDir(s.config.UploadDir)
	for _, d := range dirs {
		if d.IsDir() {
			_ = os.Remove(filepath.Join(s.config.UploadDir, d.Name())) // only an empty one goes
		}
	}
}

// forgetUploadsDaily runs forgetUploads once a day while the server runs.
func (s *Server) forgetUploadsDaily() {
	s.forgetUploads(time.Now())
	t := time.NewTicker(24 * time.Hour)
	go func() {
		defer t.Stop()
		for {
			select {
			case now := <-t.C:
				s.forgetUploads(now)
			case <-s.streams.Done():
				return
			}
		}
	}()
}
