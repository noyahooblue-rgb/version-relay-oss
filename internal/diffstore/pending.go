package diffstore

// rc5 batch 3c red stubs: replaced by the implementation in the green
// commit.

const PendingMaxAttempts = 3

type PendingCapture struct {
	Session      string `json:"session"`
	Scope        string `json:"scope"`
	RegisteredAt int64  `json:"registered_at"`
	Attempts     int    `json:"attempts"`
	LastError    string `json:"last_error,omitempty"`
}

func RegisterPendingCapture(diffDir, session, scope string) error { return nil }

func (s *Store) PendingCaptures() []PendingCapture                 { return nil }
func (s *Store) PendingBusy(session string) bool                   { return false }
func (s *Store) FailPending(session, msg string) int               { return 0 }
func (s *Store) DonePending(session string)                        {}
func (s *Store) MarkSourceDeleted(versionRel string, deleted bool) {}
func (s *Store) HasLiveSnapshot(versionRel string) bool            { return false }
