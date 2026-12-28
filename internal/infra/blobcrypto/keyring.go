// SPDX-License-Identifier: Apache-2.0

package blobcrypto

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

const keySize = 32

var keyIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// Ring holds the key-encryption keys by their IDs. The active one encrypts; the
// others only decrypt what was encrypted before they were replaced.
type Ring struct {
	active string
	keys   map[string][]byte
}

// String keeps the keys out of logs.
func (r *Ring) String() string {
	return fmt.Sprintf("key ring of %d, %q is active", len(r.keys), r.active)
}

// GoString keeps the keys out of logs.
func (r *Ring) GoString() string { return r.String() }

// LoadRing reads a key ring file.
func LoadRing(file string) (*Ring, error) {
	body, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return ParseRing(string(body))
}

// ParseRing reads a key ring: a line <key ID>:<base64 of 32 bytes> for each key,
// the active one first. Empty lines and those that start with # don't count.
// Its errors never quote the file.
func ParseRing(text string) (*Ring, error) {
	r := &Ring{keys: map[string][]byte{}}
	for i, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		id, encoded, _ := strings.Cut(line, ":")
		if !keyIDRE.MatchString(id) {
			return nil, fmt.Errorf("line %d: want <key ID>:<key>, with an ID of 1 to 64 letters, digits, '.', '_' and '-'", i+1)
		}
		key, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || len(key) != keySize {
			return nil, fmt.Errorf("line %d: the key is not the base64 of %d bytes", i+1, keySize)
		}
		if r.keys[id] != nil {
			return nil, fmt.Errorf("line %d: its key ID was used before", i+1)
		}
		r.keys[id] = key
		if r.active == "" {
			r.active = id
		}
	}
	if r.active == "" {
		return nil, errors.New("there is no key in it")
	}
	return r, nil
}
