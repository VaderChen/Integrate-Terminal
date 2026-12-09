package sshutil

import (
	"crypto/hmac"
	"crypto/sha1" // OpenSSH uses HMAC-SHA1 for hashed hostnames.
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

var knownHostsWriteMu sync.Mutex

func matchesHostToken(token, target string) bool {
	if token == target {
		return true
	}
	if !strings.HasPrefix(token, "|1|") {
		return false
	}
	saltText, hashText, ok := strings.Cut(token[len("|1|"):], "|")
	if !ok {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(saltText)
	if err != nil {
		return false
	}
	hash, err := base64.StdEncoding.DecodeString(hashText)
	if err != nil {
		return false
	}
	mac := hmac.New(sha1.New, salt)
	_, _ = mac.Write([]byte(target))
	return hmac.Equal(mac.Sum(nil), hash)
}

// removeHostTokens removes only literal or hashed entries for the selected host.
// Marked records (including revoked keys and CAs) are never modified.
func removeHostTokens(line, target string, fingerprints map[string]bool) (string, bool) {
	entry := strings.TrimLeft(line, " \t")
	end := strings.IndexAny(entry, " \t")
	if end < 0 || strings.HasPrefix(entry, "#") || strings.HasPrefix(entry, "@") {
		return line, false
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(entry[end:]))
	if err != nil || !fingerprints[ssh.FingerprintSHA256(key)] {
		return line, false
	}
	tokens := strings.Split(entry[:end], ",")
	remaining := tokens[:0]
	for _, token := range tokens {
		if !matchesHostToken(token, target) {
			remaining = append(remaining, token)
		}
	}
	if len(remaining) == len(tokens) {
		return line, false
	}
	if len(remaining) == 0 {
		return "", true
	}
	return line[:len(line)-len(entry)] + strings.Join(remaining, ",") + entry[end:], true
}

func replaceKnownHostsFile(path, content string, mode os.FileMode) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".known_hosts-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := file.Chmod(mode.Perm()); err != nil {
		_ = file.Close()
		return err
	}
	_, writeErr := file.WriteString(content)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

type knownHostsEdit struct {
	path, content string
	mode          os.FileMode
}

func prepareKnownHostsEdit(path, target string, fingerprints map[string]bool) (knownHostsEdit, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return knownHostsEdit{}, err
	}
	var out strings.Builder
	changed := false
	for _, line := range strings.SplitAfter(string(data), "\n") {
		updated, removed := removeHostTokens(line, target, fingerprints)
		changed = changed || removed
		out.WriteString(updated)
	}
	if !changed {
		return knownHostsEdit{}, nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return knownHostsEdit{}, err
	}
	if !info.Mode().IsRegular() {
		return knownHostsEdit{}, fmt.Errorf("not a regular known_hosts file: %s", path)
	}
	return knownHostsEdit{path, out.String(), info.Mode()}, nil
}

// RemoveKnownHost removes only the previously reported keys for this host.
func RemoveKnownHost(target string, previous []string) error {
	if target == "" || strings.ContainsAny(target, " \t\r\n,*?!|") || len(previous) == 0 {
		return fmt.Errorf("invalid known_hosts removal target")
	}
	knownHostsWriteMu.Lock()
	defer knownHostsWriteMu.Unlock()
	paths, err := knownHostsFiles()
	if err != nil {
		return err
	}
	fingerprints := make(map[string]bool, len(previous))
	for _, fingerprint := range previous {
		fingerprints[fingerprint] = true
	}
	var edits []knownHostsEdit
	for _, path := range paths {
		edit, err := prepareKnownHostsEdit(path, target, fingerprints)
		if err != nil {
			return err
		}
		if edit.path != "" {
			edits = append(edits, edit)
		}
	}
	if len(edits) == 0 {
		return fmt.Errorf("no matching old host key found in known_hosts")
	}
	for _, edit := range edits {
		if err := replaceKnownHostsFile(edit.path, edit.content, edit.mode); err != nil {
			return fmt.Errorf("update known_hosts: %w", err)
		}
	}
	return nil
}
