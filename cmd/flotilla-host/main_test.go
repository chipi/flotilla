package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKeyAndChainFiles(t *testing.T) {
	dir := t.TempDir()
	if _, err := loadKey(dir, false); err == nil {
		t.Fatal("run made a key: only enrol may")
	}
	k1, err := loadKey(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(keyPath(dir)); st.Mode().Perm() != 0o600 {
		t.Fatalf("the key is %v", st.Mode().Perm())
	}
	k2, err := loadKey(dir, true) // enrolling again keeps the key
	if err != nil || !k1.Equal(k2) {
		t.Fatalf("a second enrol replaced the key: %v", err)
	}
	if err := saveChain(dir, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := saveChain(dir, []byte("two")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(chainPath(dir))
	if string(b) != "two" {
		t.Fatalf("the chain file: %q", b)
	}
	if _, err := os.Stat(chainPath(dir) + ".new"); err == nil {
		t.Fatal("a temp file left behind")
	}
	if (opts{addr: "x:1"}).need() == nil || (opts{serverName: "x"}).need() == nil {
		t.Fatal("ran without -addr or -server-name")
	}
}

func TestFollowPath(t *testing.T) {
	state, follow := t.TempDir(), t.TempDir()
	o := opts{state: state, follow: follow, identity: "w-bugfix-n"}
	if err := writeFollow(o.followPath(), "sha-1234567"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(follow, "w-bugfix-n.version"))
	if err != nil || string(b) != "sha-1234567\n" {
		t.Fatalf("the follow file: %q %v", b, err)
	}
	if left, _ := filepath.Glob(filepath.Join(follow, "*.new")); len(left) != 0 {
		t.Fatalf("a temp file left behind: %v", left)
	}
	o.follow = ""
	if got := o.followPath(); got != filepath.Join(state, followFile) {
		t.Fatalf("without -follow: %s", got)
	}
}
