package synopsis

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The blocks of the input (SPEC §8.13.3), in their fixed order.
const (
	BlockTranscript = iota
	BlockOnscreen
	BlockCaptions
	blockCount
)

// blockHeaders are the first lines of the blocks, by block.
var blockHeaders = [blockCount]string{"Transcript:", "On-screen text:", "Shot descriptions:"}

// Line is one input line: its time in whole seconds and its text, with each
// run of white space replaced by one space and the surrounding white space
// removed (SPEC §8.13.3).
type Line struct {
	Sec   int64
	Text  string
	Block int
}

// render is the line as the input writes it: "[HH:MM:SS] text".
func (l Line) render() string {
	return "[" + formatSec(l.Sec) + "] " + l.Text
}

// NormalizeText replaces each run of white space (line breaks included) with
// one space and removes the surrounding white space.
func NormalizeText(s string) string {
	return strings.Join(strings.FieldsFunc(s, unicode.IsSpace), " ")
}

// FormatTime writes a time in milliseconds as HH:MM:SS: the whole hours with
// at least two digits, then the minutes and the seconds with two digits each.
// The time is rounded down to the second. A negative time is written as 0.
func FormatTime(ms int64) string {
	return formatSec(msToSec(ms))
}

func msToSec(ms int64) int64 {
	if ms < 0 {
		return 0
	}
	return ms / 1000
}

func formatSec(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	return fmt.Sprintf("%02d:%02d:%02d", sec/3600, (sec/60)%60, sec%60)
}

// Material is what the input of one document is made from (SPEC §8.13.3):
// the source transcript's language and the lines of the three blocks.
type Material struct {
	language string
	blocks   [blockCount][]Line
	// lastOnscreen is the text of the on-screen line written last, so a line
	// that repeats it is not written again.
	lastOnscreen string
	hasOnscreen  bool
}

// SetLanguage records the source transcript's language. It is written only
// when it is not empty and holds at most MaxLanguageRunes code points.
func (m *Material) SetLanguage(lang string) {
	lang = NormalizeText(lang)
	if lang == "" || utf8.RuneCountInString(lang) > MaxLanguageRunes {
		m.language = ""
		return
	}
	m.language = lang
}

// Language returns the language the input names, or "".
func (m *Material) Language() string { return m.language }

// AddTranscript adds the line of one transcript chunk. A line with no text is
// not written.
func (m *Material) AddTranscript(startMS int64, text string) {
	m.add(BlockTranscript, startMS, text)
}

// AddOnscreen adds one line of an on-screen text chunk. A line with no text,
// or whose text equals the text of the on-screen line written just before
// it, is not written.
func (m *Material) AddOnscreen(startMS int64, text string) {
	text = NormalizeText(text)
	if text == "" {
		return
	}
	if m.hasOnscreen && text == m.lastOnscreen {
		return
	}
	m.lastOnscreen, m.hasOnscreen = text, true
	m.blocks[BlockOnscreen] = append(m.blocks[BlockOnscreen], Line{Sec: msToSec(startMS), Text: text, Block: BlockOnscreen})
}

// AddCaption adds the line of one shot caption chunk.
func (m *Material) AddCaption(startMS int64, text string) {
	m.add(BlockCaptions, startMS, text)
}

func (m *Material) add(block int, startMS int64, text string) {
	text = NormalizeText(text)
	if text == "" {
		return
	}
	m.blocks[block] = append(m.blocks[block], Line{Sec: msToSec(startMS), Text: text, Block: block})
}

// TranscriptLines is the number of transcript lines. A document with none has
// nothing to summarize.
func (m *Material) TranscriptLines() int { return len(m.blocks[BlockTranscript]) }

// Text is the input of the whole document (SPEC §8.13.3).
func (m *Material) Text() string {
	return assemble(m.language, "", m.blocks)
}

// assemble writes the blocks in their fixed order, separated by one empty
// line. The first block is the Language: line, then the Part: line when
// there is one. A block with no line is not written.
func assemble(language, partLine string, blocks [blockCount][]Line) string {
	var out []string
	var head []string
	if language != "" {
		head = append(head, "Language: "+language)
	}
	if partLine != "" {
		head = append(head, partLine)
	}
	if len(head) > 0 {
		out = append(out, strings.Join(head, "\n"))
	}
	for b := 0; b < blockCount; b++ {
		if len(blocks[b]) == 0 {
			continue
		}
		var sb strings.Builder
		sb.WriteString(blockHeaders[b])
		for _, l := range blocks[b] {
			sb.WriteByte('\n')
			sb.WriteString(l.render())
		}
		out = append(out, sb.String())
	}
	return strings.Join(out, "\n\n")
}

// Part is one request of a document (SPEC §8.13.3): the input of a whole
// document (Count 1), or of part Index+1 of Count.
type Part struct {
	Index int
	Count int
	// StartMS and EndMS are the time range of the part, in whole seconds as
	// milliseconds. The last part has no end bound for the merge (§8.13.5).
	StartMS int64
	EndMS   int64
	Input   string
}

// Last reports whether the part is the last one of its document.
func (p Part) Last() bool { return p.Index == p.Count-1 }

// Split returns the requests of a document: one part with the whole input
// when it is not longer than maxInputChars code points, else the fewest parts
// in time order by the rules of SPEC §8.13.3.
func (m *Material) Split(maxInputChars int) []Part {
	whole := m.Text()
	if utf8.RuneCountInString(whole) <= maxInputChars {
		return []Part{{Index: 0, Count: 1, Input: whole}}
	}
	groups := m.fill(maxInputChars - PartLineReserve)
	n := len(groups)
	parts := make([]Part, n)
	for k, g := range groups {
		start := g[0].Sec
		end := g[len(g)-1].Sec
		if k+1 < n {
			end = groups[k+1][0].Sec
		}
		partLine := fmt.Sprintf("Part: %d of %d, %s to %s", k+1, n, formatSec(start), formatSec(end))
		parts[k] = Part{
			Index: k, Count: n, StartMS: start * 1000, EndMS: end * 1000,
			Input: assemble(m.language, partLine, byBlock(g)),
		}
	}
	return parts
}

// sequence puts the lines of all blocks in one sequence in time order. Lines
// with the same time keep the block order and then their order in the block.
func (m *Material) sequence() []Line {
	var seq []Line
	for b := 0; b < blockCount; b++ {
		seq = append(seq, m.blocks[b]...)
	}
	sort.SliceStable(seq, func(i, j int) bool { return seq[i].Sec < seq[j].Sec })
	return seq
}

// byBlock sorts the lines of one part back into their blocks, in sequence
// order.
func byBlock(lines []Line) [blockCount][]Line {
	var out [blockCount][]Line
	for _, l := range lines {
		out[l.Block] = append(out[l.Block], l)
	}
	return out
}

// partLength counts the code points of a part's input without its Part:
// line, from the line lengths of each block.
type partLength struct {
	langLen  int // the Language: block, 0 when there is none
	blockLen [blockCount]int
}

func newPartLength(language string) partLength {
	pl := partLength{}
	if language != "" {
		pl.langLen = utf8.RuneCountInString("Language: " + language)
	}
	return pl
}

// with returns the length after the line is added.
func (pl partLength) with(l Line) partLength {
	next := pl
	if next.blockLen[l.Block] == 0 {
		next.blockLen[l.Block] = utf8.RuneCountInString(blockHeaders[l.Block])
	}
	next.blockLen[l.Block] += 1 + utf8.RuneCountInString(l.render())
	return next
}

// total is the length of the assembled input: the blocks and one empty line
// between two blocks.
func (pl partLength) total() int {
	blocks, sum := 0, 0
	if pl.langLen > 0 {
		blocks, sum = 1, pl.langLen
	}
	for _, n := range pl.blockLen {
		if n > 0 {
			blocks++
			sum += n
		}
	}
	if blocks > 1 {
		sum += 2 * (blocks - 1)
	}
	return sum
}

// fill fills the parts in sequence order. A part ends before the line that
// would make its input longer than limit. A single line that is longer than
// limit alone is cut at the last code point that fits.
func (m *Material) fill(limit int) [][]Line {
	var groups [][]Line
	var cur []Line
	length := newPartLength(m.language)
	for _, l := range m.sequence() {
		next := length.with(l)
		if next.total() <= limit {
			cur, length = append(cur, l), next
			continue
		}
		if len(cur) > 0 {
			groups = append(groups, cur)
			cur, length = nil, newPartLength(m.language)
			next = length.with(l)
		}
		if next.total() > limit {
			l = cutLine(l, next.total()-limit)
			next = length.with(l)
		}
		cur, length = append(cur, l), next
	}
	if len(cur) > 0 {
		groups = append(groups, cur)
	}
	return groups
}

// cutLine removes over code points from the end of the line's text. A text
// shorter than that becomes empty; the line keeps its time.
func cutLine(l Line, over int) Line {
	runes := []rune(l.Text)
	keep := len(runes) - over
	if keep < 0 {
		keep = 0
	}
	l.Text = string(runes[:keep])
	return l
}
