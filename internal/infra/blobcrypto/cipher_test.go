// SPDX-License-Identifier: Apache-2.0

package blobcrypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Work-Fort/Factory/internal/domain"
)

const smallExp = minChunkExp

var blob = domain.BlobKey{NamespaceID: "ns_1", RepoID: "img_1", Digest: domain.Digest("sha256:" + strings.Repeat("a", 64))}

func line(id string, b byte) string {
	return id + ":" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, keySize)) + "\n"
}

func cipherOf(t *testing.T, factory domain.FactoryID, lines ...string) *Cipher {
	t.Helper()
	ring, err := ParseRing(strings.Join(lines, ""))
	if err != nil {
		t.Fatal(err)
	}
	return New(factory, ring)
}

func content(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i ^ i>>8 ^ i>>16)
	}
	return b
}

func sealed(t *testing.T, c *Cipher, plain []byte, exp int) []byte {
	t.Helper()
	r, size, err := c.encrypt(blob, int64(len(plain)), bytes.NewReader(plain), exp)
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil || int64(len(out)) != size {
		t.Fatalf("%d bytes, announced as %d: %v", len(out), size, err)
	}
	return out
}

func open(c *Cipher, key domain.BlobKey, id string, body io.Reader) ([]byte, error) {
	r, err := c.Decrypt(key, id, body)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestRoundTrip(t *testing.T) {
	c := cipherOf(t, "fac_1", line("k1", 1))
	for _, exp := range []int{smallExp, chunkExp, maxChunkExp} {
		size := 1 << exp
		for _, n := range []int{0, 1, size - 1, size, size + 1, 2 * size, 2*size + 7} {
			plain := content(n)
			body := sealed(t, c, plain, exp)
			if want := len(magic) + 2 + 2 + saltSize + n + max((n+size-1)/size, 1)*tagSize; len(body) != want {
				t.Errorf("%d bytes in chunks of %d: %d encrypted, want %d", n, size, len(body), want)
			}
			if exp == chunkExp && c.CiphertextSize(int64(n)) != int64(len(body)) {
				t.Errorf("CiphertextSize(%d) = %d, not %d", n, c.CiphertextSize(int64(n)), len(body))
			}
			got, err := open(c, blob, "k1", bytes.NewReader(body))
			if err != nil || !bytes.Equal(got, plain) {
				t.Errorf("%d bytes in chunks of %d: %d came back, %v", n, size, len(got), err)
			}
		}
	}
	// However the bytes arrive.
	plain := content(3<<smallExp + 5)
	r, _, err := c.encrypt(blob, int64(len(plain)), iotest.HalfReader(bytes.NewReader(plain)), smallExp)
	if err != nil {
		t.Fatal(err)
	}
	got, err := open(c, blob, "k1", iotest.OneByteReader(iotest.DataErrReader(r)))
	if err != nil || !bytes.Equal(got, plain) {
		t.Errorf("%d came back in small pieces, %v", len(got), err)
	}
}

// TestFormat decrypts by the description of the format alone.
func TestFormat(t *testing.T) {
	c := cipherOf(t, "fac_1", line("k1", 7))
	plain := content(chunkSizeForTest + 3)
	body := sealed(t, c, plain, chunkExp)
	head := "WFENC\x01\x12\x02k1"
	if string(body[:len(head)]) != head {
		t.Fatalf("header %q", body[:len(head)])
	}
	header := body[:len(head)+32]
	var info []byte
	for _, f := range []string{"workfort.factory.blob.v1", "fac_1", "ns_1", "img_1", string(blob.Digest), "k1"} {
		info = append(append(info, 0, 0, 0, byte(len(f))), f...)
	}
	dek, err := hkdf.Key(sha256.New, bytes.Repeat([]byte{7}, 32), header[len(head):], string(info), 32)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	first, last := body[len(header):len(header)+chunkSizeForTest+16], body[len(header)+chunkSizeForTest+16:]
	a, err := aead.Open(nil, make([]byte, 12), first, append(bytes.Clone(header), make([]byte, 9)...))
	if err != nil {
		t.Fatal(err)
	}
	b, err := aead.Open(nil, []byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1}, last, append(bytes.Clone(header), 0, 0, 0, 0, 0, 0, 0, 1, 1))
	if err != nil || !bytes.Equal(append(a, b...), plain) {
		t.Fatalf("not the plaintext: %v", err)
	}
}

const chunkSizeForTest = 256 << 10

func TestEveryAttemptHasItsOwnSalt(t *testing.T) {
	c := cipherOf(t, "fac_1", line("k1", 1))
	seen := map[string]bool{}
	for range 50 {
		body := sealed(t, c, []byte("same"), chunkExp)
		salt, rest := string(body[10:10+saltSize]), string(body[10+saltSize:])
		if seen[salt] || seen[rest] {
			t.Fatal("a salt or a ciphertext came twice")
		}
		seen[salt], seen[rest] = true, true
	}
	c.random = iotest.ErrReader(errors.New("no randomness"))
	if _, _, err := c.Encrypt(blob, 0, bytes.NewReader(nil)); err == nil {
		t.Error("encrypted without a salt")
	}
}

func TestDecryptRefuses(t *testing.T) {
	c := cipherOf(t, "fac_1", line("k1", 1), line("k2", 2))
	const size, sealedSize = 1 << smallExp, 1<<smallExp + tagSize
	plain := content(3*size + 100)
	good := sealed(t, c, plain, smallExp)
	head := int(headerSize("k1"))
	chunk := func(i int) []byte { return good[head+i*sealedSize : min(head+(i+1)*sealedSize, len(good))] }
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	with := func(at int, b byte) []byte {
		out := bytes.Clone(good)
		out[at] = b
		return out
	}
	full := sealed(t, c, content(2*size), smallExp)
	empty := sealed(t, c, nil, smallExp)
	bad := map[string][]byte{
		"nothing":                      nil,
		"another magic":                with(0, 'X'),
		"another version":              with(5, 2),
		"chunks that are too small":    with(6, minChunkExp-1),
		"chunks that are too large":    with(6, maxChunkExp+1),
		"another chunk size":           with(6, smallExp+1),
		"no key ID":                    with(7, 0),
		"a key ID that is too long":    with(7, 65),
		"another key ID":               with(9, '2'),
		"another salt":                 with(10, good[10]^1),
		"half a header":                good[:head-1],
		"only a header":                good[:head],
		"no last chunk":                good[:head+3*sealedSize],
		"no last chunk, of full ones":  full[:head+sealedSize],
		"half a chunk":                 good[:head+sealedSize/2],
		"less than a tag":              good[:head+3*sealedSize+tagSize-1],
		"a byte less":                  good[:len(good)-1],
		"a byte more":                  join(good, []byte{0}),
		"a byte more after full ones":  join(full, []byte{0}),
		"a byte more after none":       join(empty, []byte{0}),
		"none twice":                   join(empty, empty[head:]),
		"chunks in another order":      join(good[:head], chunk(1), chunk(0), chunk(2), chunk(3)),
		"a chunk twice":                join(good[:head], chunk(0), chunk(0), chunk(1), chunk(2), chunk(3)),
		"a chunk less":                 join(good[:head], chunk(0), chunk(2), chunk(3)),
		"the last chunk twice":         join(good, chunk(3)),
		"the last chunk of another":    join(good[:head], chunk(0), chunk(1), chunk(2), sealed(t, c, plain, smallExp)[head+3*sealedSize:]),
		"the chunks of another header": join(sealed(t, c, plain, smallExp)[:head], good[head:]),
		"the plaintext itself":         plain,
	}
	for i := range len(good) {
		if i < head+40 || i%509 == 0 || i > len(good)-40 {
			bad[fmt.Sprintf("a flipped bit at %d", i)] = with(i, good[i]^0x10)
		}
	}
	for what, body := range bad {
		got, err := open(c, blob, "k1", bytes.NewReader(body))
		if !errors.Is(err, domain.ErrCiphertext) {
			t.Errorf("%s: %v", what, err)
		}
		if !bytes.HasPrefix(plain, got) {
			t.Errorf("%s: gave out %d bytes that are not the plaintext", what, len(got))
		}
	}
	if got, err := open(c, blob, "k1", bytes.NewReader(good)); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("the good one: %v", err)
	}

	// It belongs to one place only.
	other := map[string]domain.BlobKey{"namespace": blob, "repository": blob, "digest": blob, "shifted": blob}
	for what, change := range map[string]func(*domain.BlobKey){
		"namespace":  func(k *domain.BlobKey) { k.NamespaceID = "ns_2" },
		"repository": func(k *domain.BlobKey) { k.RepoID = "img_2" },
		"digest":     func(k *domain.BlobKey) { k.Digest = domain.Digest("sha256:" + strings.Repeat("b", 64)) },
		"shifted":    func(k *domain.BlobKey) { k.NamespaceID, k.RepoID = "ns_1i", "mg_1" },
	} {
		k := other[what]
		change(&k)
		if got, err := open(c, k, "k1", bytes.NewReader(good)); !errors.Is(err, domain.ErrCiphertext) || len(got) > 0 {
			t.Errorf("another %s: %d bytes, %v", what, len(got), err)
		}
	}
	if got, err := open(cipherOf(t, "fac_2", line("k1", 1)), blob, "k1", bytes.NewReader(good)); !errors.Is(err, domain.ErrCiphertext) || len(got) > 0 {
		t.Errorf("another factory: %d bytes, %v", len(got), err)
	}
	if got, err := open(cipherOf(t, "fac_1", line("k1", 9)), blob, "k1", bytes.NewReader(good)); !errors.Is(err, domain.ErrCiphertext) || len(got) > 0 {
		t.Errorf("another key of the same ID: %d bytes, %v", len(got), err)
	}
	if got, err := open(cipherOf(t, "fac_1", line("k2", 1)), blob, "k1", bytes.NewReader(good)); err == nil || len(got) > 0 {
		t.Errorf("without the key: %d bytes, %v", len(got), err)
	}
	if got, err := open(c, blob, "k2", bytes.NewReader(good)); !errors.Is(err, domain.ErrCiphertext) || len(got) > 0 {
		t.Errorf("another key on record: %d bytes, %v", len(got), err)
	}
}

// TestBrokenReads are no proof of damage: the next attempt may work.
func TestBrokenReads(t *testing.T) {
	c := cipherOf(t, "fac_1", line("k1", 1))
	cut := errors.New("the connection was cut")
	good := sealed(t, c, content(2<<smallExp), smallExp)
	for _, n := range []int{0, 20, 60, 1<<smallExp + 100, len(good)} {
		_, err := open(c, blob, "k1", io.MultiReader(bytes.NewReader(good[:n]), iotest.ErrReader(cut)))
		if !errors.Is(err, cut) || errors.Is(err, domain.ErrCiphertext) {
			t.Errorf("cut after %d bytes: %v", n, err)
		}
	}
	// A source of another length than it should have gives no whole ciphertext.
	for _, n := range []int{0, 9, 11, 5000} {
		r, size, err := c.Encrypt(blob, 10, bytes.NewReader(content(n)))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(r); err == nil || int64(len(got)) >= size {
			t.Errorf("%d bytes instead of 10: %d of %d encrypted, %v", n, len(got), size, err)
		}
	}
	if _, _, err := c.Encrypt(blob, -1, bytes.NewReader(nil)); err == nil {
		t.Error("took a negative size")
	}
	f := frame{index: maxChunks}
	if _, _, err := f.next(true); err == nil {
		t.Error("a chunk index over the limit")
	}
}

func TestRotation(t *testing.T) {
	old := sealed(t, cipherOf(t, "fac_1", line("old", 1)), []byte("x"), chunkExp)
	c := cipherOf(t, "fac_1", "# rotated\n\n", line("new", 2), line("old", 1))
	if c.ActiveKeyID() != "new" || !c.HasKey("old") || c.HasKey("other") {
		t.Fatalf("ring: %v", c.ring)
	}
	if got, err := open(c, blob, "old", bytes.NewReader(old)); err != nil || string(got) != "x" {
		t.Errorf("with the old key: %q, %v", got, err)
	}
	if got, err := open(c, blob, "new", bytes.NewReader(sealed(t, c, []byte("y"), chunkExp))); err != nil || string(got) != "y" {
		t.Errorf("with the new key: %q, %v", got, err)
	}
}

func TestParseRing(t *testing.T) {
	secret := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xAB}, keySize))
	for what, text := range map[string]string{
		"empty": "", "only comments": "# a\n\n", "no ID": ":" + secret, "no key": "k", "an ID with a space": "a b:" + secret,
		"a long ID": strings.Repeat("a", 65) + ":" + secret, "31 bytes": "k:" + base64.StdEncoding.EncodeToString(make([]byte, 31)),
		"33 bytes": "k:" + base64.StdEncoding.EncodeToString(make([]byte, 33)), "no base64": "k:" + strings.Repeat("!", 44),
		"an ID twice": "k:" + secret + "\nj:" + secret + "\nk:" + secret, "a bad second line": "k:" + secret + "\nj:" + secret[:20],
	} {
		if _, err := ParseRing(text); err == nil || strings.Contains(err.Error(), secret[:12]) {
			t.Errorf("%s: %v", what, err)
		}
	}
	r, err := ParseRing(" # keys\r\n\r\n" + strings.Repeat("a", 64) + ":" + secret + "\r\n b.-_2:" + secret)
	if err != nil || r.active != strings.Repeat("a", 64) || len(r.keys) != 2 {
		t.Fatalf("%v, %v", r, err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if s := fmt.Sprintf(verb, r); strings.Contains(s, secret) || strings.Contains(s, "171") || strings.Contains(s, "0xab") {
			t.Errorf("%s shows the keys: %s", verb, s)
		}
	}
}
