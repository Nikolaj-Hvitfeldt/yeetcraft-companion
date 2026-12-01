package logwatcher

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

const defaultHeadSize = 4096

// Identity captures stable file identity and a head fingerprint for replacement detection.
type Identity struct {
	Path            string
	DeviceInode     string
	HeadFingerprint string
	// HeadComplete reports that HeadFingerprint covers the full head window.
	// Only a complete fingerprint is stable while the file grows, so only a
	// complete one is persisted and compared regardless of file size.
	HeadComplete bool
}

// PersistedHead returns the fingerprint to store with the file state, or
// empty when the head window was not yet full.
func (id Identity) PersistedHead() string {
	if !id.HeadComplete {
		return ""
	}
	return id.HeadFingerprint
}

// WithPersistedHead returns id with the head fingerprint stored when the
// offset was committed, so a file rewritten while the companion was stopped
// is detected on the first poll. An empty stored value leaves id unchanged.
func (id Identity) WithPersistedHead(stored string) Identity {
	if stored == "" {
		return id
	}
	id.HeadFingerprint = stored
	id.HeadComplete = true
	return id
}

// StorageKey returns the persisted file_identity value for storage.
func (id Identity) StorageKey() string {
	return id.DeviceInode
}

// ResolveIdentity reads the file head and encodes device/inode identity.
func ResolveIdentity(path string) (Identity, os.FileInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return Identity{}, nil, fmt.Errorf("open combat log: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return Identity{}, nil, fmt.Errorf("stat combat log: %w", err)
	}

	deviceInode, err := encodeFileRef(file)
	if err != nil {
		return Identity{}, nil, err
	}

	head, err := readHead(file, info.Size())
	if err != nil {
		return Identity{}, nil, err
	}

	return Identity{
		Path:            path,
		DeviceInode:     deviceInode,
		HeadFingerprint: fingerprint(head),
		HeadComplete:    len(head) == defaultHeadSize,
	}, info, nil
}

func readHead(file *os.File, size int64) ([]byte, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek combat log head: %w", err)
	}
	n := int64(defaultHeadSize)
	if size < n {
		n = size
	}
	if n == 0 {
		return nil, nil
	}
	buf := make([]byte, n)
	read, err := io.ReadFull(file, buf)
	if err != nil && err != io.ErrUnexpectedEOF {
		return nil, fmt.Errorf("read combat log head: %w", err)
	}
	return buf[:read], nil
}

func fingerprint(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// consumedEnd is the committed byte offset plus any buffered partial line: the
// file length the committed state has already seen.
func isReplacement(committed Identity, current Identity, lastInfo, currentInfo os.FileInfo, consumedEnd int64) bool {
	if committed.DeviceInode == "" {
		return false
	}
	if committed.DeviceInode != current.DeviceInode {
		return true
	}
	if lastInfo != nil && currentInfo != nil && !os.SameFile(lastInfo, currentInfo) {
		return true
	}
	if committed.HeadFingerprint == "" || current.HeadFingerprint == "" {
		return false
	}
	if committed.HeadFingerprint == current.HeadFingerprint {
		return false
	}
	// Both fingerprints cover the full head window, so appends cannot explain
	// the difference: the file was rewritten in place, whatever its size.
	if committed.HeadComplete && current.HeadComplete {
		return true
	}
	// Growing appends change the head of files smaller than the fingerprint
	// window. Once we have consumed bytes, only treat a *shorter* file with a
	// different head as replacement — Linux often reuses the inode after
	// unlink+create, which otherwise looks like an in-place truncation.
	if consumedEnd > 0 {
		return currentInfo != nil && currentInfo.Size() < consumedEnd
	}
	return true
}
