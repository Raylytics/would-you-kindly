package main

import (
	"regexp"
	"strings"
	"testing"

	"github.com/raylytics/would-you-kindly/internal/skills"
)

var (
	skillFenceRE = regexp.MustCompile("(?s)```[a-z]*\n(.*?)```")
	skillSpanRE  = regexp.MustCompile("(?s)`([^`]+)`")
)

// skillCommands returns every command a skill quotes: each line of its
// fenced blocks and each inline code span (a span may wrap a line).
func skillCommands(content string) []string {
	var out []string
	for _, m := range skillFenceRE.FindAllStringSubmatch(content, -1) {
		for _, line := range strings.Split(m[1], "\n") {
			if line = strings.TrimSpace(line); line != "" {
				out = append(out, line)
			}
		}
	}
	for _, m := range skillSpanRE.FindAllStringSubmatch(skillFenceRE.ReplaceAllString(content, "\n"), -1) {
		out = append(out, strings.Join(strings.Fields(m[1]), " "))
	}
	return out
}

// A skill is read by an agent as instructions, and the guard hook
// `wyk init` installs blocks raw `bd create` and `bd update --claim`.
// A skill that quotes either teaches a command the agent cannot run:
// wyk-project-review told agents to file missing work with `bd create
// … --labels src:agent` (would-you-kindly-qcsd). A bare `bd create`
// span names the command in prose and is not an instruction.
func TestSkills_QuoteNoCommandTheGuardBlocks(t *testing.T) {
	all, err := skills.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) == 0 {
		t.Fatal("no embedded skills")
	}
	for _, s := range all {
		for _, cmd := range skillCommands(s.Content) {
			if cmd == "bd create" {
				continue
			}
			redacted := redactQuotes(cmd)
			if bdCreateFiles(redacted) && !allowBDCreateInlineRE.MatchString(redacted) {
				t.Errorf("skill %s quotes %q, which the bd-create-guard hook blocks: use `wyk create`", s.Name, cmd)
			}
			if bdClaimsAsBDActor(redacted) && !allowBDClaimInlineRE.MatchString(redacted) {
				t.Errorf("skill %s quotes %q, which the guard hook blocks: use `wyk claim`", s.Name, cmd)
			}
		}
	}
}

func TestSkillCommands(t *testing.T) {
	got := skillCommands("file it → `bd create …\n  --labels src:agent` or\n\n```bash\nwyk create \"x\"\n\nbd close a\n```\n")
	want := []string{`wyk create "x"`, "bd close a", "bd create … --labels src:agent"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("skillCommands = %q, want %q", got, want)
	}
}

// `wyk conventions` is the other text an agent reads as instructions,
// and wyk-project-review sends agents to it. Its indented command lines
// and the -json example must not teach a command the guard blocks
// either: both still showed raw `bd create` after the skills were fixed.
func TestConventions_QuoteNoCommandTheGuardBlocks(t *testing.T) {
	var cmds []string
	for _, line := range strings.Split(conventionsBody, "\n") {
		if strings.HasPrefix(line, "    ") {
			cmds = append(cmds, strings.TrimSpace(line))
		}
	}
	if len(cmds) == 0 {
		t.Fatal("no indented command lines found in conventionsBody")
	}
	cmds = append(cmds, conventionsStructured().BdCreateExample)
	for _, cmd := range cmds {
		redacted := redactQuotes(cmd)
		if bdCreateFiles(redacted) && !allowBDCreateInlineRE.MatchString(redacted) {
			t.Errorf("wyk conventions shows %q, which the bd-create-guard hook blocks: use `wyk handoff -create` or `wyk create`", cmd)
		}
		if bdClaimsAsBDActor(redacted) && !allowBDClaimInlineRE.MatchString(redacted) {
			t.Errorf("wyk conventions shows %q, which the guard hook blocks: use `wyk claim`", cmd)
		}
	}
}
