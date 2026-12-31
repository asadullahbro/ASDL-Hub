package nodes

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentUpdateCommand(t *testing.T) {
	run := func(t *testing.T, sum string) (string, string, error) {
		dir := t.TempDir()
		stubs, bin := filepath.Join(dir, "stubs"), filepath.Join(dir, "bin")
		os.Mkdir(stubs, 0755)
		os.Mkdir(bin, 0755)
		stub := func(name, body string) {
			os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body), 0755)
		}
		stub("sudo", `exec "$@"`)
		// curl -fsSL <url> [-o <file>]; the wrong files' sums come first to catch a loose match
		stub("curl", `case "$2" in
*checksums.txt) for f in asdl-agent-linux asdl-agent-arm64-linux asdl-agent-mac asdl-agent-arm64-mac; do echo "`+sum+`  $f"; done ;;
*) printf new > "$4" ;; esac`)
		service := filepath.Join(bin, "asdl-agent-hub-example")
		os.WriteFile(service, []byte("old"), 0755)
		os.Symlink(service, filepath.Join(bin, "asdl-agent"))
		cmd := exec.Command("sh", "-c", AgentUpdateCommand)
		cmd.Env = append(os.Environ(), "PATH="+stubs+":"+os.Getenv("PATH"), "ASDL_BIN_DIR="+bin)
		out, err := cmd.CombinedOutput()
		got, _ := os.ReadFile(service)
		if fi, e := os.Lstat(filepath.Join(bin, "asdl-agent")); e != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Error("the asdl-agent link was replaced")
		}
		if left, _ := filepath.Glob(filepath.Join(bin, "*.new")); len(left) > 0 {
			t.Errorf("left behind: %v", left)
		}
		return string(got), string(out), err
	}
	good := fmt.Sprintf("%x", sha256.Sum256([]byte("new")))
	if got, out, err := run(t, good); err != nil || got != "new" {
		t.Errorf("the program the service runs was not updated (%q): %v\n%s", got, err, out)
	}
	if got, out, err := run(t, strings.Repeat("0", 64)); err == nil || got != "old" {
		t.Errorf("a wrong checksum was accepted (%q): %s", got, out)
	}
	if got, out, err := run(t, ""); err == nil || got != "old" {
		t.Errorf("a missing checksum was accepted (%q): %s", got, out)
	}
}
