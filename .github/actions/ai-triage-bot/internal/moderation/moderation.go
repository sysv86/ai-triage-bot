// Package moderation tracks per-author moderation offenses (doxxing/severe
// abuse) ACROSS runs. Actions runs are otherwise stateless and deleted
// content can't be searched afterward, so this small JSON file, committed
// to the repo via the Contents API (internal/ghclient.PutFileContent), is
// the only durable record of "has this author been warned before".
// Without it the "1st time: remove, 2nd time: also block" escalation would
// never actually trigger.
package moderation

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"aitriage/internal/ghclient"
)

// Offense is one author's moderation history.
type Offense struct {
	Count      int            `json:"count"`
	LastKind   string         `json:"last_kind"`
	Recorded   map[string]int `json:"recorded,omitempty"`
	LastNumber int            `json:"last_number"`
	LastAt     time.Time      `json:"last_at"`
}

// state is the root of the persisted JSON file.
type state struct {
	Offenses map[string]*Offense `json:"offenses"`
}

// maxAttempts bounds the read-increment-write retry loop below. The state
// file has no external locking — concurrent runs race on it, detected via
// a stale-SHA 409. A few retries absorb the common case; if it still
// fails, the caller degrades to treating the offense as first-time (see
// Record's doc comment).
const maxAttempts = 3

// Record loads the current state, increments author's offense count, and
// saves the update back, returning the NEW count (1 = first offense,
// 2+ = repeat offender). If the state file doesn't exist yet, it's created.
//
// A non-nil error means the count could NOT be persisted (repeated 409
// conflicts, or the token lacks contents:write); the caller should treat
// that as "assume first offense" rather than failing the run —
// under-escalating (skipping a deserved block) is safer than
// over-escalating (blocking on a count we couldn't confirm). Either way
// the abusive content itself is still removed by the caller.
func Record(ctx context.Context, gh *ghclient.Client, owner, repo, path, author, kind, surface string, number int) (int, error) {
	var lastErr error
	key := fmt.Sprintf("%s:%d", surface, number)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		st, sha, err := load(ctx, gh, owner, repo, path)
		if err != nil {
			return 0, fmt.Errorf("loading moderation state: %w", err)
		}

		off, ok := st.Offenses[author]
		if !ok || off == nil {
			off = &Offense{}
			st.Offenses[author] = off
		}
		if count, recorded := off.Recorded[key]; recorded {
			return count, nil
		}
		if off.Recorded == nil {
			off.Recorded = make(map[string]int)
		}
		off.Count++
		off.Recorded[key] = off.Count
		off.LastKind = kind
		off.LastNumber = number
		off.LastAt = time.Now().UTC()
		newCount := off.Count

		if err := save(ctx, gh, owner, repo, path, st, sha, author, newCount); err != nil {
			lastErr = err
			if strings.Contains(err.Error(), "HTTP 409") {
				log.Printf("moderation: state file write conflict (attempt %d/%d) — another run updated it concurrently, re-reading and retrying: %v", attempt, maxAttempts, err)
				continue
			}
			return 0, fmt.Errorf("saving moderation state: %w", err)
		}
		return newCount, nil
	}
	return 0, fmt.Errorf("saving moderation state after %d attempt(s) (concurrent writes kept conflicting): %w", maxAttempts, lastErr)
}

func load(ctx context.Context, gh *ghclient.Client, owner, repo, path string) (*state, string, error) {
	content, sha, found, err := gh.GetFileContentWithSHA(ctx, owner, repo, path, "")
	if err != nil {
		return nil, "", err
	}
	if !found {
		return &state{Offenses: map[string]*Offense{}}, "", nil
	}
	var st state
	if err := json.Unmarshal([]byte(content), &st); err != nil {
		return nil, "", fmt.Errorf("parsing %s: %w", path, err)
	}
	if st.Offenses == nil {
		st.Offenses = map[string]*Offense{}
	}
	return &st, sha, nil
}

func save(ctx context.Context, gh *ghclient.Client, owner, repo, path string, st *state, sha, author string, newCount int) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding moderation state: %w", err)
	}
	msg := fmt.Sprintf("ai-triage-bot: record moderation offense #%d for @%s", newCount, author)
	return gh.PutFileContent(ctx, owner, repo, path, msg, data, sha)
}
