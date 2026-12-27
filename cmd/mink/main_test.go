package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go-mink.dev"
	"go-mink.dev/cli/commands"
)

func TestConfigureBuildInfo(t *testing.T) {
	origVersion, origCommit, origDate := version, commit, buildDate
	prevVersion, prevCommit, prevDate := commands.Version, commands.Commit, commands.BuildDate
	t.Cleanup(func() {
		version, commit, buildDate = origVersion, origCommit, origDate
		commands.Version, commands.Commit, commands.BuildDate = prevVersion, prevCommit, prevDate
	})
	version = ""
	configureBuildInfo()
	assert.Equal(t, mink.Version(), commands.Version)
	assert.NotEmpty(t, commands.Version)

	version, commit, buildDate = "v1.8.4-rc.3", "abc", "2026-03-19"
	configureBuildInfo()
	assert.Equal(t, version, commands.Version)
	assert.Equal(t, commit, commands.Commit)
	assert.Equal(t, buildDate, commands.BuildDate)
}
