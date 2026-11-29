// Package watch reports changes to a file's content.
package watch

import (
	"crypto/sha256"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/fsnotify/fsnotify"
)

// File calls onChange with the file's content each time that content changes,
// one call at a time, on a goroutine of its own. It does not call onChange for
// the content present at the start, and a file missing at the start counts as
// empty. stop ends the watch and returns once no call is running and none will
// start. onChange must not call stop. File returns an error if the watch cannot
// be set up.
//
// File watches the directory rather than the file, because editors and
// Kubernetes replace the file instead of writing into it, which would end a
// watch on the file itself.
func File(path string, onChange func(content []byte)) (stop func(), err error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	if err := w.Add(filepath.Dir(path)); err != nil {
		w.Close()
		return nil, err
	}
	go func() {
		for err := range w.Errors {
			slog.Warn("file watch", "path", path, "err", err)
		}
	}()
	initial, _ := os.ReadFile(path)
	last := sha256.Sum256(initial)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range w.Events { // any event in the directory; the hash tells whether this file changed
			b, err := os.ReadFile(path)
			if err != nil {
				continue // the file is gone for now, and the event that brings it back reads it again
			}
			if sum := sha256.Sum256(b); sum != last {
				last = sum
				onChange(b)
			}
		}
	}()
	return func() { w.Close(); <-done }, nil
}
