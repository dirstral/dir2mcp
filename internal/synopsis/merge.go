package synopsis

import (
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/dirstral/dir2mcp/internal/editorial"
)

// Merge merges the records of the parts of a document, in part order, with no
// model request (SPEC §8.13.5). records[k] is the record of parts[k]. The
// header and the description of the parts are not used, so the result has
// none. folds give the person ids of the people merge.
func Merge(records []Record, parts []Part, folds editorial.Folds) Record {
	var out Record
	for k, rec := range records {
		if k >= len(parts) {
			break
		}
		out.Segments = append(out.Segments, clampSegments(rec.Segments, parts[k])...)
	}
	sort.SliceStable(out.Segments, func(i, j int) bool { return out.Segments[i].StartMS < out.Segments[j].StartMS })
	var all []Person
	var topics []string
	for _, rec := range records {
		all = append(all, rec.People...)
		topics = append(topics, rec.Topics...)
	}
	out.People = MergePeople(all, folds, true)
	out.Topics = uniqueStrings(topics)
	return out
}

// clampSegments applies the part bounds to the segments of one part. A
// segment before the start of the part starts at the start of the part. A
// segment at or after the end of the part is dropped, except in the last
// part, which has no end bound, and in a part that starts and ends at the
// same time, which keeps each of its segments at its start.
func clampSegments(segments []Segment, p Part) []Segment {
	zeroLength := !p.Last() && p.StartMS == p.EndMS
	var out []Segment
	for _, s := range segments {
		if s.StartMS < p.StartMS {
			s.StartMS = p.StartMS
		}
		if !p.Last() && s.StartMS >= p.EndMS {
			if !zeroLength {
				continue
			}
			s.StartMS = p.StartMS
		}
		out = append(out, s)
	}
	return out
}

// MergePeople gives one person for each person id (SPEC §7.11.4), in the
// order of the first item of each id. The first item gives the display name.
// The non-empty roles are joined with "; " in order; with uniqueRoles a role
// that repeats is kept once (the part merge of SPEC §8.13.5), else every role
// is kept (the record mapping of SPEC §7.11.4). Main is true when any item has
// true, false when an item has false and none has true, and absent otherwise.
// A name whose person id is empty is left out.
func MergePeople(people []Person, folds editorial.Folds, uniqueRoles bool) []Person {
	type entry struct {
		display string
		roles   []string
		seen    map[string]struct{}
		anyTrue bool
		anyBool bool
	}
	var order []string
	byID := map[string]*entry{}
	for _, p := range people {
		id := editorial.PersonID(p.Name, folds)
		if id == "" {
			continue
		}
		e, ok := byID[id]
		if !ok {
			e = &entry{display: strings.TrimSpace(p.Name), seen: map[string]struct{}{}}
			byID[id] = e
			order = append(order, id)
		}
		if role := strings.TrimSpace(p.Role); role != "" {
			if _, dup := e.seen[role]; !dup || !uniqueRoles {
				e.roles = append(e.roles, role)
				e.seen[role] = struct{}{}
			}
		}
		if p.Main != nil {
			e.anyBool = true
			e.anyTrue = e.anyTrue || *p.Main
		}
	}
	out := make([]Person, 0, len(order))
	for _, id := range order {
		e := byID[id]
		p := Person{Name: e.display, Role: strings.Join(e.roles, "; ")}
		if e.anyBool {
			main := e.anyTrue
			p.Main = &main
		}
		out = append(out, p)
	}
	return out
}

// uniqueStrings keeps the first of each repeated value, in order.
func uniqueStrings(values []string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, v := range values {
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// The blocks of the final input (SPEC §8.13.5), in their fixed order.
const (
	finalSegments = iota
	finalPeople
	finalTopics
	finalBlockCount
)

var finalHeaders = [finalBlockCount]string{"Segments:", "People:", "Topics:"}

// FinalInput is the input of the final request of a document in parts (SPEC
// §8.13.5): the merged segments, people and topics, with the rules of §8.13.3
// for blocks and lines. It is never longer than maxInputChars code points:
// a longer input is thinned in the order of the spec, and only the last step
// can cut it.
func FinalInput(merged Record, maxInputChars int) string {
	var blocks [finalBlockCount][]string
	for _, s := range merged.Segments {
		if text := NormalizeText(s.Text); text != "" {
			blocks[finalSegments] = append(blocks[finalSegments], "["+FormatTime(s.StartMS)+"] "+text)
		}
	}
	for _, p := range merged.People {
		line := NormalizeText(p.Name)
		if role := NormalizeText(p.Role); role != "" && line != "" {
			line += ", " + role
		}
		if line != "" {
			blocks[finalPeople] = append(blocks[finalPeople], line)
		}
	}
	for _, t := range merged.Topics {
		if text := NormalizeText(t); text != "" {
			blocks[finalTopics] = append(blocks[finalTopics], text)
		}
	}
	full := assembleFinal(blocks)
	if utf8.RuneCountInString(full) <= maxInputChars {
		return full
	}
	return thinFinal(blocks, maxInputChars)
}

func assembleFinal(blocks [finalBlockCount][]string) string {
	var out []string
	for b := 0; b < finalBlockCount; b++ {
		if len(blocks[b]) == 0 {
			continue
		}
		out = append(out, finalHeaders[b]+"\n"+strings.Join(blocks[b], "\n"))
	}
	return strings.Join(out, "\n\n")
}

// finalLength computes the code points of an assembled final input from the
// line lengths, so the search for the thinning step costs no string building.
func finalLength(lens [finalBlockCount][]int, keep [finalBlockCount][]int) int {
	blocks, sum := 0, 0
	for b := 0; b < finalBlockCount; b++ {
		if len(keep[b]) == 0 {
			continue
		}
		blocks++
		sum += utf8.RuneCountInString(finalHeaders[b])
		for _, i := range keep[b] {
			sum += 1 + lens[b][i]
		}
	}
	if blocks > 1 {
		sum += 2 * (blocks - 1)
	}
	return sum
}

// thinFinal applies the bound of the final input (SPEC §8.13.5), in this
// order, and stops as soon as the input fits:
//
//  1. keep the first segment line, every m-th line after it and the last
//     segment line, with m the smallest whole number from 2 up that fits;
//     when no m fits, keep only the first and the last segment lines;
//  2. remove people lines from the end, then topic lines from the end;
//  3. cut the input at the last code point that fits.
func thinFinal(blocks [finalBlockCount][]string, maxInputChars int) string {
	var lens, keep [finalBlockCount][]int
	for b := 0; b < finalBlockCount; b++ {
		for i, l := range blocks[b] {
			lens[b] = append(lens[b], utf8.RuneCountInString(l))
			keep[b] = append(keep[b], i)
		}
	}
	n := len(blocks[finalSegments])
	fits := func() bool { return finalLength(lens, keep) <= maxInputChars }
	render := func() string {
		var out [finalBlockCount][]string
		for b := 0; b < finalBlockCount; b++ {
			for _, i := range keep[b] {
				out[b] = append(out[b], blocks[b][i])
			}
		}
		return assembleFinal(out)
	}
	// Step 1. With m >= n - 1 the kept lines are the first and the last.
	for m := 2; m < n-1; m++ {
		keep[finalSegments] = everyMth(n, m)
		if fits() {
			return render()
		}
	}
	keep[finalSegments] = firstAndLast(n)
	if fits() {
		return render()
	}
	// Step 2.
	for _, b := range []int{finalPeople, finalTopics} {
		for len(keep[b]) > 0 {
			keep[b] = keep[b][:len(keep[b])-1]
			if fits() {
				return render()
			}
		}
	}
	// Step 3.
	text := render()
	if utf8.RuneCountInString(text) <= maxInputChars {
		return text
	}
	return string([]rune(text)[:maxInputChars])
}

// everyMth is the indexes 0, m, 2m, ... below n, and n - 1.
func everyMth(n, m int) []int {
	var out []int
	for i := 0; i < n; i += m {
		out = append(out, i)
	}
	if out[len(out)-1] != n-1 {
		out = append(out, n-1)
	}
	return out
}

// firstAndLast is the indexes 0 and n - 1, or one index when n is 1.
func firstAndLast(n int) []int {
	switch n {
	case 0:
		return nil
	case 1:
		return []int{0}
	}
	return []int{0, n - 1}
}
