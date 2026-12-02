package controllers

import (
	"strings"
	"testing"
)

func TestServiceSearchDriverAliases(t *testing.T) {
	for _, query := range []string{"Uber", "bolt", " taxi ", "drop", "lift", "drivers"} {
		if serviceSearchTerm(query) != "driver" {
			t.Fatalf("alias %q", query)
		}
	}
	for _, query := range []string{"plumber", "Airport pickup", "Hotel events"} {
		if serviceSearchTerm(query) != query {
			t.Fatalf("unrelated search changed %q", query)
		}
	}
}

func TestServiceSearchWords(t *testing.T) {
	got := strings.Join(serviceSearchWords("Plumbers, ABUJA batteries glass boxes a"), " ")
	if got != "plumber abuja batter glass box" {
		t.Fatal(got)
	}
	if len(serviceSearchWords("one two three four five six seven eight nine ten")) != 8 {
		t.Fatal("at most 8 words")
	}
}
