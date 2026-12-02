package controllers

import (
	"strings"
	"unicode"
)

// These are search aliases, not affiliations with the named ride platforms.
// Canonical driver listings include "driver" in their service category.
func serviceSearchTerm(raw string) string {
	term := strings.TrimSpace(raw)
	switch strings.ToLower(term) {
	case "drivers", "uber", "bolt", "taxi", "taxis", "drop", "drops", "lift", "lifts", "ride", "rides", "ride hailing", "ride-hailing":
		return "driver"
	}
	return term
}

// serviceSearchWords splits a search into words so each one may appear anywhere
// ("plumber abuja" finds "Abuja ... plumbing"). Plural endings are trimmed so
// "shoes" finds "shoe". At most 8 words; letters and digits only.
func serviceSearchWords(term string) []string {
	words := []string{}
	for _, raw := range strings.FieldsFunc(strings.ToLower(term), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len([]rune(raw)) < 2 {
			continue
		}
		switch {
		case len(raw) > 4 && strings.HasSuffix(raw, "ies"):
			raw = strings.TrimSuffix(raw, "ies")
		case len(raw) > 3 && strings.HasSuffix(raw, "es") && (strings.HasSuffix(raw, "shes") || strings.HasSuffix(raw, "ches") || strings.HasSuffix(raw, "xes")):
			raw = strings.TrimSuffix(raw, "es")
		case len(raw) > 3 && strings.HasSuffix(raw, "s") && !strings.HasSuffix(raw, "ss"):
			raw = strings.TrimSuffix(raw, "s")
		}
		words = append(words, raw)
		if len(words) == 8 {
			break
		}
	}
	return words
}
