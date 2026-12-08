package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectCommandFromInput(t *testing.T) {
	dir := t.TempDir()
	inputPath := filepath.Join(dir, "prs.json")
	cliffPath := filepath.Join(dir, "cliff.toml")
	outputPath := filepath.Join(dir, "notes.json")

	prs := []PullRequest{
		{
			Number: 1,
			Title:  "feat: add thing",
			Body:   "## Description\n\nAdds a thing.\n\n## Release note\n\nThing is available.\n\n## Migration note\n\nNone.\n\n*[Check our Pull Request Guidelines](https://github.com/inngest/inngest/blob/main/docs/PULL_REQUEST_GUIDELINES.md)*\n",
			Files:  []string{"pkg/execution/run.go"},
		},
	}
	data, err := json.Marshal(prs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inputPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cliffPath, []byte("exclude_paths = []\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := run([]string{"collect", "--input", inputPath, "--cliff", cliffPath, "--output", outputPath}); err != nil {
		t.Fatal(err)
	}

	notes, err := readNotesFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes.PRs) != 1 {
		t.Fatalf("PR count = %d", len(notes.PRs))
	}
	if notes.PRs[0].ReleaseNote != "Thing is available." {
		t.Fatalf("release note = %q", notes.PRs[0].ReleaseNote)
	}
	if notes.PRs[0].MigrationNote != "" {
		t.Fatalf("migration note = %q", notes.PRs[0].MigrationNote)
	}
}

func TestCollectMissingPR(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	gh := `#!/bin/sh
if [ "$3" = 5214 ]; then
  echo "$GH_ERROR" >&2
  exit 1
fi
printf '%s\n' '{"number":5215,"title":"from GitHub","body":"## Release note\n\nLive note."}'
`
	if err := os.WriteFile("gh", []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := commandOutput("git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	git("init", "-q")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "Test")
	git("config", "commit.gpgsign", "false")
	git("commit", "--allow-empty", "-qm", "base")
	if err := os.WriteFile("file with spaces", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "file with spaces")
	git("commit", "-qm", "fix(ui): read booleans (#5214)", "-m", "## Release note\n\nRead booleans.\n\n## Migration note\n\nUpdate config.")
	sha := git("rev-parse", "HEAD")
	git("commit", "--allow-empty", "-qm", "feat: another change (#5215)")
	if err := os.WriteFile("cliff.toml", []byte("exclude_paths = [\n  \"file with spaces\",\n]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_ERROR", "GraphQL: Could not resolve to a PullRequest with the number of 5214. (repository.pullRequest)")
	if err := collectNotesCommand("", "notes.json", "cliff.toml", "HEAD~2..HEAD", "owner/repo"); err != nil {
		t.Fatal(err)
	}
	notes, err := readNotesFile("notes.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(notes.PRs) != 2 {
		t.Fatalf("got %d PRs", len(notes.PRs))
	}
	pr := notes.PRs[0]
	if pr.Number != 5214 || pr.Title != "fix(ui): read booleans" || pr.MergeCommit != sha || !pr.Excluded ||
		pr.ReleaseNote != "Read booleans." || pr.MigrationNote != "Update config." {
		t.Fatalf("unexpected fallback: %+v", pr)
	}
	if notes.PRs[1].ReleaseNote != "Live note." {
		t.Fatalf("unexpected GitHub PR: %+v", notes.PRs[1])
	}

	for _, msg := range []string{"HTTP 401: Bad credentials", "API rate limit exceeded", "Could not resolve to a Repository"} {
		t.Run(msg, func(t *testing.T) {
			t.Setenv("GH_ERROR", msg)
			_, err := collectFromGitHub("HEAD~2..HEAD", "owner/repo")
			if err == nil || !strings.Contains(err.Error(), msg) {
				t.Fatalf("expected %q, got %v", msg, err)
			}
		})
	}
}
