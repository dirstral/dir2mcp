package synopsis

import (
	"strconv"

	"github.com/dirstral/dir2mcp/internal/editorial"
)

// Built is the mapping of one document record (SPEC §8.13.6).
type Built struct {
	// Description is the document-level text (header, topics, description),
	// "" when all three are empty. The caller chunks it; each chunk has the
	// document span with event `description`.
	Description string
	// People holds one annotation for each person id, in record order.
	People []editorial.Annotation
	// Segments holds the segment annotations, in time order.
	Segments        []editorial.Annotation
	SegmentsDropped int
}

// Build maps the record of a document to its annotations with the editorial
// mapping of SPEC §7.11.4 and the differences of SPEC §8.13.6: no provenance
// attribute, and a person annotation carries display_name, role when present
// and main ("true" or "false") when present. The caller adds derivation
// `generated` to every span and no sources.
func Build(rec Record, duration editorial.Duration, folds editorial.Folds) Built {
	// The editorial mapping gives the segments, the dropped count and the
	// description text. The record has no match and no extra field, so no
	// provenance attribute is added.
	ed := editorial.Build(editorial.Record{
		Header: rec.Header, Description: rec.Description, Topics: rec.Topics,
		Segments: toEditorialSegments(rec.Segments),
	}, duration, folds)
	out := Built{Description: ed.Description, SegmentsDropped: ed.SegmentsDropped}
	for _, a := range ed.Annotations {
		a.Attributes = nil
		out.Segments = append(out.Segments, a)
	}
	kind, start, end := wholeMedia(duration)
	for _, p := range MergePeople(rec.People, folds, false) {
		attrs := map[string]string{"display_name": p.Name}
		text := p.Name
		if p.Role != "" {
			attrs["role"] = p.Role
			text = p.Name + ", " + p.Role
		}
		if p.Main != nil {
			attrs["main"] = strconv.FormatBool(*p.Main)
		}
		out.People = append(out.People, editorial.Annotation{
			Text: text, SpanKind: kind, StartMS: start, EndMS: end,
			Entities: []string{editorial.PersonID(p.Name, folds)},
			Event:    editorial.EventAppears, Attributes: attrs,
		})
	}
	return out
}

func toEditorialSegments(segments []Segment) []editorial.Segment {
	out := make([]editorial.Segment, 0, len(segments))
	for _, s := range segments {
		out = append(out, editorial.Segment{StartMS: s.StartMS, Text: s.Text})
	}
	return out
}

// wholeMedia is the scope of a person annotation (SPEC §7.11.4): the time
// span [0, duration] when the duration is known, else the document span.
func wholeMedia(duration editorial.Duration) (kind string, start, end int64) {
	if duration.Known {
		return editorial.SpanTime, 0, duration.MS
	}
	return editorial.SpanDocument, 0, 0
}
