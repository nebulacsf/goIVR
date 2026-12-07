package cli

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"goivr/internal/store"
)

// ParseLeadsCSV reads the import file. The contract is deliberately forgiving
// because real lead lists come from spreadsheets:
//
//   - column 1 is the phone number (required), column 2 is an optional name;
//   - a header row is detected when the first phone cell has no digits, so
//     "phone,name" and "Phone Number" are both skipped;
//   - phones are normalised to an optional leading "+" followed by digits,
//     dropping spaces, dashes, parentheses and dots;
//   - rows without any digit, or with fewer than minDigits digits, are reported
//     as skipped instead of being inserted.
func ParseLeadsCSV(r io.Reader, minDigits int) (leads []store.LeadInput, skipped []string, err error) {
	if minDigits <= 0 {
		minDigits = 6
	}
	reader := csv.NewReader(r)
	// Tolerate ragged rows (`a ; b` exports) instead of aborting the import.
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true
	reader.LazyQuotes = true

	first := true
	lineNo := 0
	for {
		record, readErr := reader.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, skipped, fmt.Errorf("csv line %d: %w", lineNo+1, readErr)
		}
		lineNo++
		if len(record) == 0 {
			continue
		}
		rawPhone := record[0]
		if first {
			first = false
			if !hasDigit(rawPhone) {
				continue // header row
			}
		}
		phone, ok := normalizePhone(rawPhone)
		if !ok || digitCount(phone) < minDigits {
			skipped = append(skipped, strings.TrimSpace(rawPhone))
			continue
		}
		var name string
		if len(record) > 1 {
			name = strings.TrimSpace(record[1])
		}
		leads = append(leads, store.LeadInput{Phone: phone, Name: name})
	}
	return leads, skipped, nil
}

// normalizePhone keeps an optional leading "+" and the digits, dropping every
// other character. It returns ok=false when nothing usable remains.
func normalizePhone(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	var b strings.Builder
	digits := 0
	for _, r := range raw {
		switch {
		case unicode.IsDigit(r):
			b.WriteRune(r)
			digits++
		case r == '+' && b.Len() == 0:
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '.' || r == '(' || r == ')' || r == '\t':
			// cosmetic separators from spreadsheets
		default:
			// letters and symbols are not part of a phone number
		}
	}
	if digits == 0 {
		return "", false
	}
	return b.String(), true
}

func hasDigit(s string) bool { return digitCount(s) > 0 }

func digitCount(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsDigit(r) {
			n++
		}
	}
	return n
}
