package process

import (
	"os/exec"
	"strings"
	"testing"
)

// TestPeerArgsSurviveEval runs the arguments through the same shellQuote +
// eval path Spawn uses, proving the settings JSON keeps its quotes and a name
// with spaces stays one argument.
func TestPeerArgsSurviveEval(t *testing.T) {
	name := "quant-qa runner"
	parts := []string{shellQuote("printf"), shellQuote(shellQuote("[%s]\\n"))}
	for _, a := range peerArgs(name) {
		parts = append(parts, shellQuote(a))
	}
	for _, sh := range []string{"/bin/zsh", "/bin/bash"} {
		cmd := exec.Command(sh, "-c", "eval "+strings.Join(parts, " "))
		cmd.Env = peerEnv(name)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", sh, err)
		}
		want := "[--settings]\n[" + peerSettingsJSON + "]\n[--name]\n[quant-qa runner]\n"
		if string(out) != want {
			t.Errorf("%s: got %q want %q", sh, out, want)
		}
	}
}

// TestPeerArgsWithoutName still delivers peer messages, just without --name.
func TestPeerArgsWithoutName(t *testing.T) {
	args := peerArgs("  ")
	if len(args) != 2 || args[0] != "--settings" {
		t.Errorf("got %v", args)
	}
}
