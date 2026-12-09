//go:build !serve

package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestServeNotBuiltIn(t *testing.T) {
	err := runServe(nil)
	if err == nil || !strings.Contains(err.Error(), "-tags serve") {
		t.Errorf("runServe = %v", err)
	}
	if strings.Contains(usageText(), "serve") {
		t.Errorf("usage mentions serve:\n%s", usageText())
	}
	// The client links neither the database nor Discord.
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Skip("go list:", err)
	}
	for _, pkg := range []string{"modernc.org/sqlite", "github.com/bwmarrin/discordgo", "github.com/sat0ken/bambuctl/internal/store"} {
		if strings.Contains(string(out), pkg+"\n") {
			t.Errorf("the client build links %s", pkg)
		}
	}
}
