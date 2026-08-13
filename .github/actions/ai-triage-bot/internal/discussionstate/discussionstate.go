// Package discussionstate tracks, ACROSS runs, how recently each author
// has triggered the bot in a GitHub Discussion — the rate-limiting half of
// the discussions feature's spam/abuse protection (see
// internal/triage/discussion.go). Actions runs are stateless and GitHub's
// search API doesn't index discussion comments the way it indexes issues,
// so unlike internal/antispam there is no live query that can answer "how
// many times has this person done this recently" — it has to be recorded
// somewhere durable. Mirrors internal/moderation's persisted-JSON-file
// approach, but tracks a sliding window of timestamps per author rather
// than a lifetime offense count, since "has this ever happened before" and
// "how often is this happening lately" need different shapes.
package discussionstate

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"aitriage/internal/ghclient"
)

// state is the root of the persisted JSON file.
type state struct {
	// Triggers maps author login -> timestamps of their past triggers,
	// pruned to whatever window was last used to prune them (see prune).
	Triggers map[string][]time.Time `json:"triggers"`
}

// maxAttempts mirrors internal/moderation.maxAttempts — same read-modify-
// write race, same shallow retry-then-degrade rationale.
const maxAttempts = 3

// RecordTrigger records that author triggered the bot at now, prunes any
// timestamp older than window (for ANY author — keeps the file from
// growing forever), and returns the count of author's triggers remaining
// in the window AFTER this one is added (1 means "first trigger in the
// window", matching moderation.Record's count).
//
// A non-nil error means the count could NOT be persisted — the caller
// should fail OPEN (allow the trigger through) rather than block a
// legitimate maintainer over a storage hiccup or missing contents:write
// permission: unlike moderation offenses, this check only ever gates
// people already verified to have write access to the repo, so the
// downside of failing open is bounded to "one extra AI call", not a
// security gap.
func RecordTrigger(ctx context.Context, gh *ghclient.Client, owner, repo, path, author string, window time.Duration, now time.Time) (int, error) {
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		st, sha, err := load(ctx, gh, owner, repo, path)
		if err != nil {
			return 0, fmt.Errorf("loading discussion trigger state: %w", err)
		}

		prune(st, now, window)
		st.Triggers[author] = append(st.Triggers[author], now)
		newCount := len(st.Triggers[author])

		if err := save(ctx, gh, owner, repo, path, st, sha, author, newCount); err != nil {
			lastErr = err
			if strings.Contains(err.Error(), "HTTP 409") {
				log.Printf("discussionstate: state file write conflict (attempt %d/%d) — another run updated it concurrently, re-reading and retrying: %v", attempt, maxAttempts, err)
				continue
			}
			return 0, fmt.Errorf("saving discussion trigger state: %w", err)
		}
		return newCount, nil
	}
	return 0, fmt.Errorf("saving discussion trigger state after %d attempt(s) (concurrent writes kept conflicting): %w", maxAttempts, lastErr)
}

// prune drops timestamps older than now-window, for every author, and
// removes authors left with no timestamps at all.
func prune(st *state, now time.Time, window time.Duration) {
	cutoff := now.Add(-window)
	for author, times := range st.Triggers {
		kept := times[:0]
		for _, t := range times {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(st.Triggers, author)
		} else {
			st.Triggers[author] = kept
		}
	}
}

func load(ctx context.Context, gh *ghclient.Client, owner, repo, path string) (*state, string, error) {
	content, sha, found, err := gh.GetFileContentWithSHA(ctx, owner, repo, path, "")
	if err != nil {
		return nil, "", err
	}
	if !found {
		return &state{Triggers: map[string][]time.Time{}}, "", nil
	}
	var st state
	if err := json.Unmarshal([]byte(content), &st); err != nil {
		return nil, "", fmt.Errorf("parsing %s: %w", path, err)
	}
	if st.Triggers == nil {
		st.Triggers = map[string][]time.Time{}
	}
	return &st, sha, nil
}

func save(ctx context.Context, gh *ghclient.Client, owner, repo, path string, st *state, sha, author string, newCount int) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding discussion trigger state: %w", err)
	}
	msg := fmt.Sprintf("ai-triage-bot: record discussion trigger #%d in window for @%s", newCount, author)
	return gh.PutFileContent(ctx, owner, repo, path, msg, data, sha)
}
