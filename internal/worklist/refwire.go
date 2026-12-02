package worklist

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// maxRefWireString bounds a short string field of a summary or item read from a
// reference write (repository, type, state, author, avatar), beside the specific
// bounds of a title and a label.
const maxRefWireString = 256

// maxRefWireID bounds an item ID read from a reference write: one longer names no
// item gofer stores, and is refused rather than cut (a cut ID could name another).
const maxRefWireID = 1024

// errRefWire is a reference write that cannot be read within its bounds.
var errRefWire = errors.New("reference write")

// DecodeRefUpdates reads a reference write (RefUpdates, POST /agent/worklist/refs)
// from r, holding every collection to its bound as it is read, so the memory the read
// takes is bounded by those limits, never by what the request carries: at most
// MaxRefEntries summaries and MaxRefInfoBatch items, refused the moment one more
// arrives; at most MaxRefInfo indexes per item and MaxRefEntries across items,
// counted as read; each summary cut to the stored
// bounds as it is read (at most MaxRefLabels labels and colors, its title and labels
// truncated, other strings bounded), so no decoded summary is larger than what is
// kept. Unknown fields are refused. The result still needs Validate.
func DecodeRefUpdates(r io.Reader) (RefUpdates, error) {
	dec := json.NewDecoder(r)
	var w RefUpdates
	entries := 0 // indexes across every item so far, held to MaxRefEntries
	if _, err := openDelim(dec, '{'); err != nil {
		return w, err
	}
	for dec.More() {
		key, err := objectKey(dec)
		if err != nil {
			return w, err
		}
		switch key {
		case "summaries":
			err = eachElement(dec, func() error {
				if len(w.Summaries) >= MaxRefEntries {
					return fmt.Errorf("%w: more than %d summaries", errRefWire, MaxRefEntries)
				}
				s, err := decodeWireSummary(dec)
				if err != nil {
					return err
				}
				w.Summaries = append(w.Summaries, s)
				return nil
			})
		case "items":
			err = eachElement(dec, func() error {
				if len(w.Items) >= MaxRefInfoBatch {
					return fmt.Errorf("%w: more than %d items", errRefWire, MaxRefInfoBatch)
				}
				it, err := decodeWireItem(dec, MaxRefEntries-entries)
				if err != nil {
					return err
				}
				entries += len(it.Refs)
				w.Items = append(w.Items, it)
				return nil
			})
		default:
			err = fmt.Errorf("%w: unknown field %q", errRefWire, cut(key, 64))
		}
		if err != nil {
			return w, err
		}
	}
	if err := closeDelim(dec, '}'); err != nil {
		return w, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return w, fmt.Errorf("%w: data after the write", errRefWire)
	}
	return w, nil
}

// decodeWireSummary reads one summary, cut to the stored bounds as it is read.
func decodeWireSummary(dec *json.Decoder) (RefSummary, error) {
	var s RefSummary
	null, err := openDelim(dec, '{')
	if err != nil || null {
		return s, err
	}
	str := func(dst *string, max int) error {
		var v string
		if err := dec.Decode(&v); err != nil {
			return err
		}
		*dst = cut(v, max)
		return nil
	}
	for dec.More() {
		key, err := objectKey(dec)
		if err != nil {
			return s, err
		}
		switch key {
		case "repo":
			err = str(&s.Repo, maxRefWireString)
		case "number":
			err = dec.Decode(&s.Number)
		case "type":
			var t string
			err = str(&t, maxRefWireString)
			s.Type = ItemType(t)
		case "title":
			err = str(&s.Title, MaxRefTitleBytes)
		case "state":
			err = str(&s.State, maxRefWireString)
		case "state_reason":
			err = str(&s.StateReason, maxRefWireString)
		case "draft":
			err = dec.Decode(&s.Draft)
		case "merged":
			err = dec.Decode(&s.Merged)
		case "author":
			err = str(&s.Author, maxRefWireString)
		case "author_avatar":
			err = str(&s.AuthorAvatar, maxRefWireString)
		case "labels":
			err = eachElement(dec, func() error {
				var l string
				if err := dec.Decode(&l); err != nil {
					return err
				}
				if len(s.Labels) < MaxRefLabels {
					s.Labels = append(s.Labels, cut(l, MaxRefLabelBytes))
				}
				return nil
			})
		case "label_colors":
			err = eachMember(dec, func(k string) error {
				var c string
				if err := dec.Decode(&c); err != nil {
					return err
				}
				if len(s.LabelColors) < MaxRefLabels {
					if s.LabelColors == nil {
						s.LabelColors = map[string]string{}
					}
					s.LabelColors[cut(k, MaxRefLabelBytes)] = cut(c, 16)
				}
				return nil
			})
		case "resolved":
			var r *RefKey
			if r, err = decodeWireRefKey(dec); err == nil {
				s.Resolved = r
			}
		case "checked_at":
			err = decodeTime(dec, &s.CheckedAt)
		case "tried_at":
			err = decodeTime(dec, &s.TriedAt)
		case "superseded_at":
			err = decodeTime(dec, &s.SupersededAt)
		case "gone":
			err = dec.Decode(&s.Gone)
		case "unread":
			err = dec.Decode(&s.Unread)
		case "superseded":
			err = dec.Decode(&s.Superseded)
		default:
			err = fmt.Errorf("%w: unknown summary field %q", errRefWire, cut(key, 64))
		}
		if err != nil {
			return s, err
		}
	}
	return s, closeDelim(dec, '}')
}

// decodeWireItem reads one item of a reference write, its indexes capped at
// MaxRefInfo and at room, what the write's MaxRefEntries leaves after the items
// before it.
func decodeWireItem(dec *json.Decoder, room int) (ItemRefRefs, error) {
	var it ItemRefRefs
	null, err := openDelim(dec, '{')
	if err != nil || null {
		return it, err
	}
	for dec.More() {
		key, err := objectKey(dec)
		if err != nil {
			return it, err
		}
		switch key {
		case "id":
			if err = dec.Decode(&it.ID); err == nil && len(it.ID) > maxRefWireID {
				err = fmt.Errorf("%w: an item ID over %d bytes", errRefWire, maxRefWireID)
			}
		case "issue_id":
			err = dec.Decode(&it.IssueID)
		case "type":
			var t string
			if err = dec.Decode(&t); err == nil {
				it.Type = ItemType(cut(t, maxRefWireString))
			}
		case "opened_at":
			err = decodeTime(dec, &it.OpenedAt)
		case "refs":
			it.Refs = []int{}
			err = eachElement(dec, func() error {
				if len(it.Refs) >= MaxRefInfo {
					return fmt.Errorf("%w: more than %d summaries for one item", errRefWire, MaxRefInfo)
				}
				if len(it.Refs) >= room {
					return fmt.Errorf("%w: more than %d summaries counted per item", errRefWire, MaxRefEntries)
				}
				var i int
				if err := dec.Decode(&i); err != nil {
					return err
				}
				it.Refs = append(it.Refs, i)
				return nil
			})
		default:
			err = fmt.Errorf("%w: unknown item field %q", errRefWire, cut(key, 64))
		}
		if err != nil {
			return it, err
		}
	}
	return it, closeDelim(dec, '}')
}

// decodeWireRefKey reads a reference key ({"repo","number"}) or null, refusing an
// unknown field as the rest of the write does, so a misspelled field fails loudly
// rather than dropping the redirect.
func decodeWireRefKey(dec *json.Decoder) (*RefKey, error) {
	null, err := openDelim(dec, '{')
	if err != nil || null {
		return nil, err
	}
	var k RefKey
	for dec.More() {
		key, err := objectKey(dec)
		if err != nil {
			return nil, err
		}
		switch key {
		case "repo":
			var v string
			err = dec.Decode(&v)
			k.Repo = cut(v, maxRefWireString)
		case "number":
			err = dec.Decode(&k.Number)
		default:
			err = fmt.Errorf("%w: unknown reference field %q", errRefWire, cut(key, 64))
		}
		if err != nil {
			return nil, err
		}
	}
	return &k, closeDelim(dec, '}')
}

// decodeTime reads a time (RFC 3339, as time.Time encodes it) or null.
func decodeTime(dec *json.Decoder, dst *time.Time) error {
	var v *string
	if err := dec.Decode(&v); err != nil || v == nil {
		return err
	}
	if len(*v) > 64 {
		return fmt.Errorf("%w: a time over 64 bytes", errRefWire)
	}
	t, err := time.Parse(time.RFC3339Nano, *v)
	if err != nil {
		return fmt.Errorf("%w: a time that is not RFC 3339", errRefWire)
	}
	*dst = t
	return nil
}

// openDelim reads the opening delimiter d, or null (reported, and nothing to read).
func openDelim(dec *json.Decoder, d json.Delim) (null bool, err error) {
	tok, err := dec.Token()
	if err != nil {
		return false, fmt.Errorf("%w: %v", errRefWire, err)
	}
	if tok == nil {
		return true, nil
	}
	if got, ok := tok.(json.Delim); !ok || got != d {
		return false, fmt.Errorf("%w: expected %q", errRefWire, d)
	}
	return false, nil
}

// closeDelim reads the closing delimiter d.
func closeDelim(dec *json.Decoder, d json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%w: %v", errRefWire, err)
	}
	if got, ok := tok.(json.Delim); !ok || got != d {
		return fmt.Errorf("%w: expected %q", errRefWire, d)
	}
	return nil
}

// objectKey reads an object member's key.
func objectKey(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", fmt.Errorf("%w: %v", errRefWire, err)
	}
	k, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("%w: expected a field name", errRefWire)
	}
	return k, nil
}

// eachElement reads an array (or null), calling each for every element; each reads
// the element itself.
func eachElement(dec *json.Decoder, each func() error) error {
	null, err := openDelim(dec, '[')
	if err != nil || null {
		return err
	}
	for dec.More() {
		if err := each(); err != nil {
			return err
		}
	}
	return closeDelim(dec, ']')
}

// eachMember reads an object (or null), calling each with every member's key; each
// reads the value itself.
func eachMember(dec *json.Decoder, each func(key string) error) error {
	null, err := openDelim(dec, '{')
	if err != nil || null {
		return err
	}
	for dec.More() {
		k, err := objectKey(dec)
		if err != nil {
			return err
		}
		if err := each(k); err != nil {
			return err
		}
	}
	return closeDelim(dec, '}')
}

// cut is s truncated to max bytes on a UTF-8 boundary.
func cut(s string, max int) string { return truncateUTF8(s, max) }
