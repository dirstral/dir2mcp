package onscreen

import (
	"sort"
	"strings"

	"github.com/dirstral/dir2mcp/internal/shots"
)

// PersistentMinFrames is the smallest number of sample times of a video for
// which a text can be persistent (SPEC §8.12.5).
const PersistentMinFrames = 3

// PersistentIoU is the IoU above which two boxes are at the same place
// (SPEC §8.12.5).
const PersistentIoU = 0.5

// IoU is the area of the intersection of two boxes divided by the area of
// their union (SPEC §8.12.5). A kept box has a positive area, so the divisor
// of two kept boxes is never zero; a zero divisor gives 0.
func IoU(a, b Box) float64 {
	w := max(0, min(a.X2, b.X2)-max(a.X1, b.X1))
	h := max(0, min(a.Y2, b.Y2)-max(a.Y1, b.Y1))
	inter := w * h
	union := (a.X2-a.X1)*(a.Y2-a.Y1) + (b.X2-b.X1)*(b.Y2-b.Y1) - inter
	if union <= 0 {
		return 0
	}
	return inter / union
}

// placedLine is one kept line of a text with the index of its frame.
type placedLine struct {
	frame int
	box   Box
}

// PersistentTexts returns the persistent texts of a video (SPEC §8.12.5).
// frames are the kept frames in time order, n is the number of sample times
// of the video and share is media.onscreen_text.persistent_share.
//
// Each kept line of a text T is a candidate. The support of a candidate with
// the box b is the number of frames that hold at least one line of T whose
// box has an IoU with b greater than 0.5; the candidate's own frame counts.
// The count of T is the largest support of its candidates. T is persistent
// when n is at least 3 and the count is at least share * n, with no
// rounding.
func PersistentTexts(frames []Frame, n int, share float64) map[string]bool {
	out := map[string]bool{}
	if n < PersistentMinFrames {
		return out
	}
	byText := map[string][]placedLine{}
	for fi, f := range frames {
		for _, l := range f.Lines {
			byText[l.Text] = append(byText[l.Text], placedLine{frame: fi, box: l.Box})
		}
	}
	need := share * float64(n)
	for text, lines := range byText {
		if countReaches(lines, need) {
			out[text] = true
		}
	}
	return out
}

// countReaches reports whether the count of one text (the largest support of
// its candidates) is at least need. lines are in frame order. It stops at the
// first candidate whose support reaches need, and it skips the search when
// the text is in fewer frames than need, so a logo on every frame of a long
// video costs one pass, not one pass for each of its lines.
func countReaches(lines []placedLine, need float64) bool {
	frames, last := 0, -1
	for _, l := range lines {
		if l.frame != last {
			frames++
			last = l.frame
		}
	}
	if float64(frames) < need {
		return false
	}
	// Candidates with the same box have the same support, so each distinct
	// box is tried once. A text that a backend places at a few fixed
	// positions (a ticker that alternates, for example) then costs one pass
	// for each position, not one pass for each of its lines.
	tried := make(map[Box]bool)
	for _, c := range lines {
		if tried[c.box] {
			continue
		}
		tried[c.box] = true
		if float64(supportOf(c.box, lines)) >= need {
			return true
		}
	}
	return false
}

// supportOf is support, as a variable so that a package test can count the
// calls.
var supportOf = support

// support is the number of frames that hold at least one of lines whose box
// has an IoU with b greater than PersistentIoU. lines are in frame order.
func support(b Box, lines []placedLine) int {
	count, last := 0, -1
	for _, l := range lines {
		if l.frame == last || IoU(b, l.box) <= PersistentIoU {
			continue
		}
		count++
		last = l.frame
	}
	return count
}

// Group is the lines of one normalized text in one shot, or in the
// persistent chunk (SPEC §8.12.5).
type Group struct {
	Text string // the normalized text
	Box  Box    // the box of its first line in line order
	Role string // the first role of its lines in line order; empty for none
}

// Chunk is one chunk of the representation (SPEC §8.12.6): the groups of a
// shot, or the persistent groups of the whole video, with the time range of
// its span.
type Chunk struct {
	StartMS    int
	EndMS      int
	Groups     []Group
	Persistent bool
}

// Text is the chunk text: the texts of its groups in order, one line for
// each group.
func (c Chunk) Text() string {
	texts := make([]string, len(c.Groups))
	for i, g := range c.Groups {
		texts[i] = g.Text
	}
	return strings.Join(texts, "\n")
}

// Role is the role attribute of the chunk's span (SPEC §8.12.6): present only
// when every group has a role and all these roles are equal.
func (c Chunk) Role() (string, bool) {
	if len(c.Groups) == 0 {
		return "", false
	}
	role := c.Groups[0].Role
	for _, g := range c.Groups {
		if g.Role == "" || g.Role != role {
			return "", false
		}
	}
	return role, true
}

// BuildChunks turns the kept frames of a video into chunks (SPEC §8.12.5,
// §8.12.6). frames are the kept frames in time order, list are the shots of
// the video, n is the number of sample times and share is
// media.onscreen_text.persistent_share.
//
// The result has one chunk for each shot with at least one group, in shot
// order, and then one chunk [0, D) for the persistent texts when the video
// has any, where D is the end of the last shot.
func BuildChunks(frames []Frame, list []shots.Shot, n int, share float64) []Chunk {
	if len(list) == 0 {
		return nil
	}
	persistent := PersistentTexts(frames, n, share)
	var out []Chunk
	fi := 0
	for _, sh := range list {
		var inShot []Frame
		for fi < len(frames) && frames[fi].TMS < sh.EndMS {
			if frames[fi].TMS >= sh.StartMS {
				inShot = append(inShot, frames[fi])
			}
			fi++
		}
		if groups := groupLines(inShot, func(text string) bool { return !persistent[text] }); len(groups) > 0 {
			out = append(out, Chunk{StartMS: sh.StartMS, EndMS: sh.EndMS, Groups: groups})
		}
	}
	if groups := groupLines(frames, func(text string) bool { return persistent[text] }); len(groups) > 0 {
		out = append(out, Chunk{StartMS: 0, EndMS: list[len(list)-1].EndMS, Groups: groups, Persistent: true})
	}
	return out
}

// groupLines groups the lines of frames whose text keep accepts by
// normalized text, so case counts, and orders the groups in reading order of
// their first box: by y1, then x1, then text in code point order.
func groupLines(frames []Frame, keep func(text string) bool) []Group {
	index := map[string]int{}
	var groups []Group
	for _, f := range frames {
		for _, l := range f.Lines {
			if !keep(l.Text) {
				continue
			}
			i, ok := index[l.Text]
			if !ok {
				index[l.Text] = len(groups)
				groups = append(groups, Group(l))
				continue
			}
			if groups[i].Role == "" {
				groups[i].Role = l.Role
			}
		}
	}
	sort.SliceStable(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if a.Box.Y1 != b.Box.Y1 {
			return a.Box.Y1 < b.Box.Y1
		}
		if a.Box.X1 != b.Box.X1 {
			return a.Box.X1 < b.Box.X1
		}
		return a.Text < b.Text
	})
	return groups
}

// DropTexts removes every line whose text drop accepts from frames, and
// returns the kept frames with, for each dropped text, the time of the first
// frame that shows it. The ingest service uses it for the secret screen of
// SPEC §8.12.6, which drops a matching text from every group.
func DropTexts(frames []Frame, drop func(text string) bool) ([]Frame, map[string]int) {
	dropped := map[string]int{}
	verdict := map[string]bool{}
	out := make([]Frame, 0, len(frames))
	for _, f := range frames {
		kept := Frame{TMS: f.TMS}
		for _, l := range f.Lines {
			match, ok := verdict[l.Text]
			if !ok {
				match = drop(l.Text)
				verdict[l.Text] = match
			}
			if !match {
				kept.Lines = append(kept.Lines, l)
				continue
			}
			if _, seen := dropped[l.Text]; !seen {
				dropped[l.Text] = f.TMS
			}
		}
		out = append(out, kept)
	}
	return out, dropped
}
