package lifecycle

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMergeCommitConfigResolution(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	content := "[merge_commit]\ntimeout = \"2s\"\n[merge_commit.sources]\n\"/srv/repo\" = [\"echo\", \"abc\"]\n"
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := Resolve(nil, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	argv := r.Config.MergeCommit.Sources["/srv/repo"]
	if len(argv) != 2 || argv[1] != "abc" || r.Config.MergeCommit.Timeout != "2s" {
		t.Fatalf("wrong config: %+v", r.Config.MergeCommit)
	}
}
