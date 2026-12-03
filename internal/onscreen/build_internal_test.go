package onscreen

import "testing"

// TestCountReachesTriesEachBoxOnce guards the cost of the persistent rule
// (SPEC §8.12.5): candidates with the same box have the same support, so a
// text at three fixed positions costs three support passes, not one pass for
// each of its lines.
func TestCountReachesTriesEachBoxOnce(t *testing.T) {
	boxes := []Box{{0.1, 0.1, 0.3, 0.2}, {0.1, 0.7, 0.6, 0.8}, {0.6, 0.1, 0.9, 0.2}}
	lines := make([]placedLine, 900)
	for i := range lines {
		lines[i] = placedLine{frame: i, box: boxes[i%3]}
	}
	calls := 0
	orig := supportOf
	supportOf = func(b Box, ls []placedLine) int { calls++; return orig(b, ls) }
	t.Cleanup(func() { supportOf = orig })

	if countReaches(lines, 0.5*900) {
		t.Fatal("each position supports 300 of 900 frames, which does not reach 450")
	}
	if calls != 3 {
		t.Fatalf("support ran %d times, want 3 (one for each distinct box)", calls)
	}
}
