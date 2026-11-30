package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRelayGitURL(t *testing.T) {
	for listen, want := range map[string]string{
		"127.0.0.1:9899": "http://127.0.0.1:9899/v1/git/demo",
		"0.0.0.0:9899":   "http://127.0.0.1:9899/v1/git/demo",
		":9899":          "http://127.0.0.1:9899/v1/git/demo",
		"[::1]:9899":     "http://[::1]:9899/v1/git/demo",
		"127.0.0.1:0":    "",
		"nonsense":       "",
	} {
		got, err := relayGitURL(listen, "demo")
		assert.Equal(t, want, got, listen)
		assert.Equal(t, want == "", err != nil, listen)
	}
}

func TestCheckpointDirIsBesideTheWorktree(t *testing.T) {
	assert.Equal(t, "/srv/work/.gt-checkpoints/gt-demo-x.git", checkpointDir("/srv/work/tree", "gt-demo-x"))
}
