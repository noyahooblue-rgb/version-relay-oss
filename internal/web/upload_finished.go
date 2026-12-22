package web

import (
	"sync"
	"time"
)

// finishedUploads remembers for a while what /api/upload/complete
// answered for a landed file. The landing consumes the upload session,
// so a browser that lost the answer (network cut while the server was
// checking a large file) could otherwise only learn that the session is
// gone or that the target exists: its own file. In memory only; after
// a restart the browser starts over as before.
type finishedUploads struct {
	mu sync.Mutex
	m  map[string]*finishedUpload
}

type finishedUpload struct {
	mu   sync.Mutex // held while one request completes this upload
	refs int        // requests holding or waiting for mu; guarded by finishedUploads.mu

	list string // list_sha256 of the request that landed it
	at   time.Time
	resp map[string]any // nil until landed
}

const finishedUploadTTL = time.Hour

// begin makes requests to complete the same upload wait for each other,
// so that a repeated one sees the finished bookkeeping of the first.
// The entry is per user: nobody learns about another user's upload.
func (f *finishedUploads) begin(user, id string, now time.Time) (*finishedUpload, func()) {
	key := user + "\x00" + id
	f.mu.Lock()
	for k, u := range f.m {
		if u.refs == 0 && now.Sub(u.at) > finishedUploadTTL {
			delete(f.m, k)
		}
	}
	if f.m == nil {
		f.m = map[string]*finishedUpload{}
	}
	u := f.m[key]
	if u == nil {
		u = &finishedUpload{}
		f.m[key] = u
	}
	u.refs++
	f.mu.Unlock()
	u.mu.Lock()
	return u, func() {
		u.mu.Unlock()
		f.mu.Lock()
		defer f.mu.Unlock()
		// Without refs nobody else touches u, so resp is final here.
		if u.refs--; u.refs == 0 && u.resp == nil {
			delete(f.m, key)
		}
	}
}
