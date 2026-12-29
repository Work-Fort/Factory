// SPDX-License-Identifier: Apache-2.0

// Package blobcrypto encrypts the blobs that go to object storage, as streams of
// chunks, so that memory doesn't grow with the blob.
//
// An encrypted blob is a header and one or more chunks:
//
//	magic      6 bytes   "WFENC" and the version, 1
//	chunk_exp  1 byte    chunks hold 1 << chunk_exp bytes of plaintext
//	kid_len    1 byte    1 to 64
//	kid        kid_len   the ID of the key-encryption key (KEK)
//	salt       32 bytes  random, new for each encryption
//	chunks               AES-256-GCM: the ciphertext and a tag of 16 bytes
//
// Version 1 writes chunk_exp 18, chunks of 256 KiB, and reads 12 to 22, 4 KiB to
// 4 MiB. A blob has at most 1 << 32 chunks: 1 PiB in what is written now.
//
// Each blob has a key of its own: HKDF-SHA256 of the KEK, with the salt, and with
// an info that names the blob and where it belongs. info is a list of strings,
// each after its length as a big-endian uint32: "workfort.factory.blob.v1", the
// factory ID, namespace ID, repository ID, digest and kid.
//
// All chunks but the last are full. A blob without any bytes has one empty chunk;
// no other blob has an empty one. The nonce of a chunk is its index as a
// big-endian uint64 and then a big-endian uint32, which is 1 for the last chunk
// and else 0. Its additional data are the header, the index as a big-endian
// uint64 and a byte that is 1 for the last chunk and else 0.
package blobcrypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/Work-Fort/Factory/internal/domain"
)

const (
	magic      = "WFENC\x01"
	keyContext = "workfort.factory.blob.v1"
	saltSize   = 32
	tagSize    = 16
	nonceSize  = 12

	chunkExp    = 18 // of what is encrypted: 256 KiB
	minChunkExp = 12 // of what is decrypted
	maxChunkExp = 22

	maxChunks = 1 << 32
)

// Cipher encrypts and decrypts the blobs of one factory.
type Cipher struct {
	factory domain.FactoryID
	ring    *Ring
	random  io.Reader
}

var _ domain.BlobCipher = (*Cipher)(nil)

// New returns a Cipher.
func New(factory domain.FactoryID, ring *Ring) *Cipher { return &Cipher{factory, ring, rand.Reader} }

// ActiveKeyID implements domain.BlobCipher.
func (c *Cipher) ActiveKeyID() string { return c.ring.active }

// HasKey implements domain.BlobCipher.
func (c *Cipher) HasKey(id string) bool { return c.ring.keys[id] != nil }

func corrupt(format string, args ...any) error {
	return fmt.Errorf("%w: %s", domain.ErrCiphertext, fmt.Sprintf(format, args...))
}

func info(fields ...string) string {
	var b []byte
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return string(b)
}

// aead returns the cipher of one encryption of a blob.
func (c *Cipher) aead(key domain.BlobKey, id string, salt []byte) (cipher.AEAD, error) {
	kek := c.ring.keys[id]
	if kek == nil {
		return nil, fmt.Errorf("the key ring has no key %q", id)
	}
	dek, err := hkdf.Key(sha256.New, kek, salt,
		info(keyContext, string(c.factory), string(key.NamespaceID), string(key.RepoID), string(key.Digest), id), keySize)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// frame makes the nonce and the additional data of chunks.
type frame struct {
	header []byte
	index  uint64
}

func (f *frame) next(last bool) (nonce, data []byte, err error) {
	if f.index >= maxChunks {
		return nil, nil, errors.New("the blob has too many chunks")
	}
	flag := byte(0)
	if last {
		flag = 1
	}
	nonce = binary.BigEndian.AppendUint64(make([]byte, 0, nonceSize), f.index)
	nonce = binary.BigEndian.AppendUint32(nonce, uint32(flag))
	data = append(make([]byte, 0, len(f.header)+9), f.header...)
	data = append(binary.BigEndian.AppendUint64(data, f.index), flag)
	f.index++
	return nonce, data, nil
}

// chunks is how many chunks a blob of size bytes has.
func chunks(size int64, exp int) int64 {
	if size == 0 {
		return 1
	}
	return (size-1)>>exp + 1
}

func headerSize(id string) int64 { return int64(len(magic) + 2 + len(id) + saltSize) }

// CiphertextSize is the size of a blob of size bytes, encrypted with the active key.
func (c *Cipher) CiphertextSize(size int64) int64 {
	return headerSize(c.ring.active) + size + chunks(size, chunkExp)*tagSize
}

// Encrypt implements domain.BlobCipher.
func (c *Cipher) Encrypt(key domain.BlobKey, size int64, plaintext io.Reader) (io.Reader, int64, error) {
	return c.encrypt(key, size, plaintext, chunkExp)
}

func (c *Cipher) encrypt(key domain.BlobKey, size int64, plaintext io.Reader, exp int) (io.Reader, int64, error) {
	if size < 0 || chunks(size, exp) > maxChunks {
		return nil, 0, fmt.Errorf("a blob of %d bytes can't be encrypted", size)
	}
	id := c.ring.active
	salt := make([]byte, saltSize)
	if _, err := io.ReadFull(c.random, salt); err != nil {
		return nil, 0, err
	}
	aead, err := c.aead(key, id, salt)
	if err != nil {
		return nil, 0, err
	}
	header := append([]byte(magic), byte(exp), byte(len(id)))
	header = append(append(header, id...), salt...)
	s := &sealer{plaintext: plaintext, left: size, aead: aead, frame: frame{header: header}}
	s.chunk = make([]byte, min(size, 1<<exp), min(size, 1<<exp)+tagSize)
	s.out.Reset(header)
	return s, int64(len(header)) + size + chunks(size, exp)*tagSize, nil
}

// sealer reads as the encrypted blob.
type sealer struct {
	plaintext io.Reader
	left      int64 // of the plaintext
	aead      cipher.AEAD
	frame     frame
	chunk     []byte
	out       bytes.Reader // what is encrypted and not yet read
	err       error        // once out is empty
}

func (s *sealer) Read(p []byte) (int, error) {
	for len(p) > 0 && s.out.Len() == 0 {
		if s.err != nil {
			return 0, s.err
		}
		s.seal()
	}
	if len(p) == 0 {
		return 0, nil
	}
	return s.out.Read(p)
}

// seal encrypts the next chunk. The last is only made once the plaintext has
// ended where it should.
func (s *sealer) seal() {
	n := min(int64(len(s.chunk)), s.left)
	plain := s.chunk[:n]
	if _, err := io.ReadFull(s.plaintext, plain); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		s.err = fmt.Errorf("read what to encrypt: %w", err)
		return
	}
	s.left -= n
	last := s.left == 0
	if last {
		switch _, err := io.ReadFull(s.plaintext, make([]byte, 1)); err {
		case io.EOF:
		case nil:
			s.err = errors.New("what to encrypt is longer than the blob")
			return
		default:
			s.err = fmt.Errorf("read what to encrypt: %w", err)
			return
		}
	}
	nonce, data, err := s.frame.next(last)
	if err != nil {
		s.err = err
		return
	}
	s.out.Reset(s.aead.Seal(plain[:0], nonce, plain, data))
	if last {
		s.err = io.EOF
	}
}

// Decrypt implements domain.BlobCipher.
func (c *Cipher) Decrypt(key domain.BlobKey, id string, ciphertext io.Reader) (io.Reader, error) {
	if !c.HasKey(id) {
		return nil, fmt.Errorf("the key ring has no key %q", id)
	}
	start := make([]byte, len(magic)+2)
	if err := fill(ciphertext, start, "header"); err != nil {
		return nil, err
	}
	exp, idLen := int(start[len(magic)]), int(start[len(magic)+1])
	switch {
	case string(start[:len(magic)]) != magic:
		return nil, corrupt("it doesn't begin as this version does")
	case exp < minChunkExp || exp > maxChunkExp:
		return nil, corrupt("the chunk size is out of range")
	case idLen < 1 || idLen > 64:
		return nil, corrupt("the key ID is too short or too long")
	}
	rest := make([]byte, idLen+saltSize)
	if err := fill(ciphertext, rest, "header"); err != nil {
		return nil, err
	}
	if string(rest[:idLen]) != id {
		return nil, corrupt("it names another key than %q", id)
	}
	aead, err := c.aead(key, id, rest[idLen:])
	if err != nil {
		return nil, err
	}
	// One byte more than a chunk, to see if another follows.
	return &opener{ciphertext: ciphertext, aead: aead, frame: frame{header: append(start, rest...)}, buf: make([]byte, 1<<exp+tagSize+1)}, nil
}

// readFull reads until buf is full. Only a stream that ended there gives io.EOF,
// never one that was cut off with another error.
func readFull(r io.Reader, buf []byte) (n int, err error) {
	for idle := 0; n < len(buf) && err == nil; {
		var m int
		m, err = r.Read(buf[n:])
		n += m
		if idle++; m > 0 {
			idle = 0
		} else if err == nil && idle > 100 {
			err = io.ErrNoProgress
		}
	}
	if n == len(buf) {
		err = nil
	}
	return n, err
}

func fill(r io.Reader, buf []byte, what string) error {
	_, err := readFull(r, buf)
	if err == io.EOF {
		return corrupt("the %s is cut off", what)
	}
	return err
}

// opener reads as the plaintext. It gives out nothing that wasn't authenticated.
type opener struct {
	ciphertext io.Reader
	aead       cipher.AEAD
	frame      frame
	buf        []byte
	ahead      int          // bytes at the start of buf that belong to the next chunk
	out        bytes.Reader // what is decrypted and not yet read
	carry      byte         // the byte ahead, while out uses buf
	err        error        // once out is empty
}

func (o *opener) Read(p []byte) (int, error) {
	for len(p) > 0 && o.out.Len() == 0 {
		if o.err != nil {
			return 0, o.err
		}
		o.open()
	}
	if len(p) == 0 {
		return 0, nil
	}
	return o.out.Read(p)
}

func (o *opener) open() {
	if o.ahead == 1 {
		o.buf[0] = o.carry
	}
	n, err := readFull(o.ciphertext, o.buf[o.ahead:])
	n += o.ahead
	if err != nil && err != io.EOF {
		o.err = err
		return
	}
	last := err == io.EOF
	chunk := o.buf[:n]
	if !last {
		chunk = o.buf[:n-1]
		o.carry, o.ahead = o.buf[n-1], 1
	}
	if len(chunk) < tagSize || len(chunk) == tagSize && o.frame.index > 0 {
		o.err = corrupt("chunk %d is cut off", o.frame.index)
		return
	}
	index := o.frame.index
	nonce, data, err := o.frame.next(last)
	if err != nil {
		o.err = corrupt("%v", err)
		return
	}
	plain, err := o.aead.Open(chunk[:0], nonce, chunk, data)
	if err != nil {
		o.err = corrupt("chunk %d is not as it was written, or not in its place", index)
		return
	}
	o.out.Reset(plain)
	if last {
		o.err = io.EOF
	}
}
