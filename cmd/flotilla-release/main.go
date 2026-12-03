// flotilla-release signs host agent builds (ADR-0006 §9): for each binary named flotilla-host-<os>-<arch>, it writes
// <binary>.manifest and <binary>.sig beside it. CI runs it in the flotillad image's build, with the release key from its
// secret store mounted as a file; the key is never anywhere else.
//
//	flotilla-release -key-file FILE -version sha-<7> -built UNIX BINARY...
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/chipi/flotilla/internal/release"
)

var nameRe = regexp.MustCompile(`^flotilla-host-([a-z0-9]+)-([a-z0-9]+)$`)

func main() {
	keyFile := flag.String("key-file", "", "the release key, PKCS#8 PEM")
	version := flag.String("version", "", "the build's version, sha-<7>")
	built := flag.Int64("built", 0, "the signing time, unix seconds")
	flag.Parse()
	if err := sign(*keyFile, *version, *built, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "flotilla-release:", err)
		os.Exit(1)
	}
}

func sign(keyFile, version string, built int64, bins []string) error {
	if len(bins) == 0 {
		return errors.New("no binary to sign")
	}
	kb, err := os.ReadFile(keyFile)
	if err != nil {
		return err
	}
	key, err := release.ParsePrivateKey(kb)
	if err != nil {
		return err
	}
	for _, b := range bins {
		m := nameRe.FindStringSubmatch(filepath.Base(b))
		if m == nil {
			return fmt.Errorf("%s is not named flotilla-host-<os>-<arch>", b)
		}
		bin, err := os.ReadFile(b)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(bin)
		body, sig, err := release.Sign(key, release.Manifest{Version: version, Built: built, OS: m[1], Arch: m[2], SHA256: hex.EncodeToString(sum[:])})
		if err != nil {
			return fmt.Errorf("%s: %w", b, err)
		}
		if err := os.WriteFile(b+".manifest", body, 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(b+".sig", sig, 0o644); err != nil {
			return err
		}
		fmt.Printf("signed %s: %s\n", filepath.Base(b), body)
	}
	return nil
}
