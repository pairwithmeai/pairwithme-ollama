package repository

import (
	"strings"
	"testing"
)

func TestRequestValid(t *testing.T) {
	for _, r := range []Request{
		{Action: "find", Keyword: "skills", Page: 2}, {Action: "find", Keyword: ".pairwithmeai"},
		{Action: "list"}, {Action: "list", Path: "docs", Page: 10}, {Action: "history", Path: "docs/a & b.md"},
		{Action: "read", Path: "é.md", Commit: strings.Repeat("A", 40), StartLine: 2},
	} {
		if !r.Valid() {
			t.Errorf("rejected valid request: %+v", r)
		}
	}
	for _, r := range []Request{
		{Action: "find"}, {Action: "find", Keyword: "skills .pairwithmeai"}, {Action: "find", Keyword: "repo:other"}, {Action: "find", Keyword: "../skills"},
		{Action: "find", Keyword: "skills", Path: "cmd"}, {Action: "find", Keyword: "skills", StartLine: 2},
		{Action: "find", Keyword: strings.Repeat("a", 81)}, {Action: "list", Keyword: "skills"},
		{Action: "write", Path: "README.md"}, {Action: "read"}, {Action: "list", Path: "/README.md"},
		{Action: "read", Path: "docs/../README.md"}, {Action: "read", Path: "docs\\README.md"},
		{Action: "history", Path: "https://github.com/acme/repo"}, {Action: "read", Path: "docs/\x00"},
		{Action: "list", Path: strings.Repeat("d/", 12) + "file"}, {Action: "history", Commit: "main"},
		{Action: "read", Path: "README.md", Page: 1}, {Action: "list", Page: 11}, {Action: "history", StartLine: 1},
	} {
		if r.Valid() {
			t.Errorf("accepted invalid request: %+v", r)
		}
	}
}
