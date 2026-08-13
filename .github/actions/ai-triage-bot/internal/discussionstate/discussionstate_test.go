package discussionstate

import (
	"testing"
	"time"
)

func TestPrune(t *testing.T) {
	now := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	window := time.Hour

	st := &state{Triggers: map[string][]time.Time{
		"alice": {now.Add(-2 * time.Minute), now.Add(-2 * time.Hour)},
		"bob":   {now.Add(-3 * time.Hour)},
		"carol": {},
	}}

	prune(st, now, window)

	alice := st.Triggers["alice"]
	if len(alice) != 1 || !alice[0].Equal(now.Add(-2*time.Minute)) {
		t.Errorf("alice must keep only the recent trigger, got %v", alice)
	}
	if _, ok := st.Triggers["bob"]; ok {
		t.Error("bob has no recent triggers and must be removed")
	}
	if _, ok := st.Triggers["carol"]; ok {
		t.Error("carol has an empty history and must be removed")
	}
}
