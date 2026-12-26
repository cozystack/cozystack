// SPDX-License-Identifier: Apache-2.0

package labeler

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// A layout value pasted from a document can carry a multibyte character,
// and a cut through it would leave the note invalid UTF-8.
func TestInvalidLayoutNoteCutsOnACharacterBoundary(t *testing.T) {
	cut := eventNoteLimit - len(". "+invalidLayoutConsequence) - len("...")
	for _, start := range []int{cut - 2, cut - 1} {
		err := errors.New(strings.Repeat("a", start) + "–" + strings.Repeat("b", 400))
		note := invalidLayoutNote(err)
		if !utf8.ValidString(note) || len(note) > eventNoteLimit || !strings.HasSuffix(note, invalidLayoutConsequence) {
			t.Errorf("dash at %d: note of %d bytes, valid UTF-8 %t, want at most %d bytes ending in the consequence",
				start, len(note), utf8.ValidString(note), eventNoteLimit)
		}
	}
}

func TestInvalidLayoutNoteCutsOnlyWhatDoesNotFit(t *testing.T) {
	budget := eventNoteLimit - len(". "+invalidLayoutConsequence)
	if note := invalidLayoutNote(errors.New(strings.Repeat("a", budget))); len(note) != eventNoteLimit || strings.Contains(note, "...") {
		t.Errorf("an error of exactly the budget was cut: %d bytes", len(note))
	}
	if note := invalidLayoutNote(errors.New(strings.Repeat("a", budget+1))); len(note) > eventNoteLimit || !strings.Contains(note, "...") {
		t.Errorf("an error one byte over the budget gave a note of %d bytes", len(note))
	}
}

func TestInvalidLayoutNoteKeepsAShortError(t *testing.T) {
	if note := invalidLayoutNote(errors.New("parsing the layout: x")); note != "parsing the layout: x. "+invalidLayoutConsequence {
		t.Errorf("note = %q, want the whole error and the consequence", note)
	}
}
