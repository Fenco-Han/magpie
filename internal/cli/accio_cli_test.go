package cli

import (
	"strings"
	"testing"
)

// TestAccioCmdUsage: the command's own help names what it does, and an
// unknown form is the usage.
func TestAccioCmdUsage(t *testing.T) {
	if got := helpFor([]string{"accio"}); !strings.Contains(got, "magpie accio") {
		t.Errorf("help: %q", got)
	}
	err := accioCmd([]string{"nonsense"})
	if err == nil || !strings.Contains(err.Error(), "usage: magpie accio") {
		t.Fatalf("%v", err)
	}
	if err := accioCmd([]string{"url"}); err != nil {
		t.Fatal(err)
	}
}
