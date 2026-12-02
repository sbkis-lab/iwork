package main

import (
	"os"
	"regexp"
	"strconv"
	"testing"
)

// The CLI states the API version it speaks; the server, the one it serves.
// Bumping one and not the other would make every request a 426.
func TestCLIAndServerAgreeOnTheAPIVersion(t *testing.T) {
	src, err := os.ReadFile("../iwork")
	if err != nil {
		t.Skip("not in the repo checkout")
	}
	m := regexp.MustCompile(`(?m)^IWORK_API_VERSION=(\d+)$`).FindSubmatch(src)
	if m == nil {
		t.Fatal("iwork no longer sets IWORK_API_VERSION")
	}
	if v, _ := strconv.Atoi(string(m[1])); v != apiVersion {
		t.Fatalf("iwork speaks API v%d, iworkd serves v%d", v, apiVersion)
	}
}

// docs/agents.md is what 'iwork guide' prints, kept where people browse docs.
func TestTheGuideInDocsIsTheOneAgentsGet(t *testing.T) {
	docs, err := os.ReadFile("../docs/agents.md")
	if err != nil {
		t.Skip("not in the repo checkout")
	}
	served, _ := DefaultTemplate("agent-guide")
	if string(docs) != served {
		t.Fatal("docs/agents.md and server/templates/agent-guide.md differ; copy one over the other")
	}
}
