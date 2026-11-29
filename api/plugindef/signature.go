package plugindef

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"
)

// A plugin's digest and its signature.
//
// The digest covers the manifest, the evaluated definition and every
// file of the plugin's folder but its signature. A review shows it,
// install and accept take it, and an author signs it: plugin.sig in the
// folder holds one line, the signer's public key and an Ed25519
// signature of the digest. A source that trusts keys installs only
// plugins one of them signed.

// SignatureFile is the file in a plugin's folder that holds its
// signature. The digest leaves it out.
const SignatureFile = "plugin.sig"

// KeyPrefix starts a public key's text.
const KeyPrefix = "ed25519:"

// signed is what a signature signs: this, then the digest.
const signed = "rookery plugin digest\x00"

// Digest names what a review shows, an install accepts and an author
// signs: the manifest, the encoded definition and the plugin's files
// by path, without its signature.
func Digest(manifest, definition []byte, files map[string][]byte) []byte {
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00", len(manifest))
	h.Write(manifest)
	fmt.Fprintf(h, "%d\x00", len(definition))
	h.Write(definition)
	names := make([]string, 0, len(files))
	for n := range files {
		if n != SignatureFile {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(h, "%s\x00%d\x00", n, len(files[n]))
		h.Write(files[n])
	}
	return h.Sum(nil)
}

// skipped are folders that are never part of a plugin.
var skipped = map[string]bool{".git": true, "node_modules": true, "target": true}

// Skipped says a folder of this name is never part of a plugin.
func Skipped(name string) bool { return skipped[name] }

// ReadFiles reads every regular file below root, by its path under root,
// leaving out the folders Skipped names.
func ReadFiles(fsys fs.FS, root string) (map[string][]byte, error) {
	out := map[string][]byte{}
	err := fs.WalkDir(fsys, root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipped[d.Name()] && name != root {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		rel := name
		if root != "." {
			rel = strings.TrimPrefix(strings.TrimPrefix(name, root), "/")
		}
		out[rel] = b
		return nil
	})
	return out, err
}

// KeyText is a public key as people and sources write it:
// ed25519:<base64>.
func KeyText(k ed25519.PublicKey) string {
	return KeyPrefix + base64.StdEncoding.EncodeToString(k)
}

// ParseKey reads a public key's text.
func ParseKey(s string) (ed25519.PublicKey, error) {
	b64, ok := strings.CutPrefix(strings.TrimSpace(s), KeyPrefix)
	b, err := base64.StdEncoding.DecodeString(b64)
	if !ok || err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%q is not a public key; one reads %s and 44 characters of base64", s, KeyPrefix)
	}
	return ed25519.PublicKey(b), nil
}

// Sign is the plugin.sig of a digest, signed with key.
func Sign(key ed25519.PrivateKey, digest []byte) []byte {
	sig := ed25519.Sign(key, append([]byte(signed), digest...))
	pub, _ := key.Public().(ed25519.PublicKey)
	return []byte(KeyText(pub) + " " + base64.StdEncoding.EncodeToString(sig) + "\n")
}

// ErrUnsigned is Signer's error for a plugin without plugin.sig.
var ErrUnsigned = errors.New("it is not signed")

// Signer checks a plugin's plugin.sig against its digest and answers
// the key that signed it. ErrUnsigned when there is no signature.
func Signer(files map[string][]byte, digest []byte) (string, error) {
	b, ok := files[SignatureFile]
	if !ok {
		return "", ErrUnsigned
	}
	key, sig, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	pub, err := ParseKey(key)
	if err != nil {
		return "", fmt.Errorf("its %s: %w", SignatureFile, err)
	}
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || !ed25519.Verify(pub, append([]byte(signed), digest...), raw) {
		return "", fmt.Errorf("its %s does not match it: it changed after %s signed it, or was signed with another release's SDK", SignatureFile, key)
	}
	return KeyText(pub), nil
}

// Trusted says whether a plugin may be installed from a source that
// trusts keys: any plugin when it trusts none, otherwise only one that
// one of them signed. When not, it says why.
func Trusted(keys []string, files map[string][]byte, digest []byte) (signer string, why string) {
	signer, err := Signer(files, digest)
	if len(keys) == 0 {
		return signer, ""
	}
	switch {
	case err != nil:
		return "", "the source installs only plugins signed by a key it trusts, and " + err.Error()
	case !slices.Contains(keys, signer):
		return signer, "the source installs only plugins signed by a key it trusts, and " + signer + " is not one"
	}
	return signer, ""
}

// NewKey makes a signing key, as a PEM file's contents, and its public
// key's text.
func NewKey() (private []byte, public string, err error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, "", err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), KeyText(pub), nil
}

// ParsePrivateKey reads a signing key NewKey made.
func ParsePrivateKey(b []byte) (ed25519.PrivateKey, error) {
	blk, _ := pem.Decode(bytes.TrimSpace(b))
	if blk == nil || blk.Type != "PRIVATE KEY" {
		return nil, errors.New("not a PEM private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("not an Ed25519 key")
	}
	return ek, nil
}
