package epic

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
)

// epicChunkMagic is the header every Epic CDN chunk starts with. A chunk is not the file
// bytes: it is a container with its own header, a payload length, and a payload that is
// zlib-compressed unless the header says otherwise.
const epicChunkMagic uint32 = 0xB1FE3AA2

// epicChunkStoredCompressed and epicChunkStoredEncrypted are the bits of the header's
// storedAs field.
const (
	epicChunkStoredCompressed = 0x1
	epicChunkStoredEncrypted  = 0x2
)

// ErrChunkEncrypted reports a chunk whose payload is AES-GCM encrypted. The key lives in the
// build's manifest secrets, which this project does not yet carry, so the ingest stops here
// rather than writing bytes it cannot interpret.
var ErrChunkEncrypted = errors.New("epic: chunk is encrypted")

// epicChunk is one decoded chunk container: its identity as Epic states it, and the
// uncompressed bytes the file is assembled from.
type epicChunk struct {
	Guid         [4]uint32
	Hash         uint64
	StoredAs     uint8
	Uncompressed uint32
	Data         []byte
}

// decodeEpicChunk reads one chunk response.
//
// The header layout, as Epic's writer serialises it (legendary/models/chunk.py):
//
//	u32 magic, u32 headerVersion, u32 headerSize, u32 compressedSize,
//	16 bytes guid, u64 hash, u8 storedAs,
//	[version >= 2] 20 bytes sha1, u8 hashType,
//	[version >= 3] u32 uncompressedSize,
//	[version >= 4] 16 bytes secretGuid, 16 bytes encryptionTag
//
// The payload starts at headerSize, is compressedSize long, and is zlib-compressed unless
// storedAs says otherwise. Reading the body as file bytes — which is what this project did
// until a real chunk arrived — would put the header into the install tree and never
// inflate the payload, so every file would be corrupt at the wrong size.
func decodeEpicChunk(raw []byte) (*epicChunk, error) {
	c := newEpicCursor(raw)
	magic, err := c.u32()
	if err != nil {
		return nil, fmt.Errorf("epic: chunk is too short to hold a header: %w", err)
	}
	if magic != epicChunkMagic {
		return nil, fmt.Errorf("epic: chunk magic mismatch: 0x%08x", magic)
	}
	chunk := &epicChunk{}
	headerVersion, err := c.u32()
	if err != nil {
		return nil, fmt.Errorf("epic: chunk header version: %w", err)
	}
	headerSize, err := c.u32()
	if err != nil {
		return nil, fmt.Errorf("epic: chunk header size: %w", err)
	}
	compressedSize, err := c.u32()
	if err != nil {
		return nil, fmt.Errorf("epic: chunk payload size: %w", err)
	}
	if chunk.Guid, err = readEpicGuid(c); err != nil {
		return nil, fmt.Errorf("epic: chunk guid: %w", err)
	}
	if chunk.Hash, err = c.u64(); err != nil {
		return nil, fmt.Errorf("epic: chunk hash: %w", err)
	}
	if chunk.StoredAs, err = c.u8(); err != nil {
		return nil, fmt.Errorf("epic: chunk storedAs: %w", err)
	}
	if headerVersion >= 2 {
		if _, err := c.read(20); err != nil { // sha1 of the uncompressed payload
			return nil, fmt.Errorf("epic: chunk sha1: %w", err)
		}
		if _, err := c.u8(); err != nil { // hash type
			return nil, fmt.Errorf("epic: chunk hash type: %w", err)
		}
	}
	if headerVersion >= 3 {
		if chunk.Uncompressed, err = c.u32(); err != nil {
			return nil, fmt.Errorf("epic: chunk uncompressed size: %w", err)
		}
	}
	if headerVersion >= 4 {
		if _, err := readEpicGuid(c); err != nil { // secret guid
			return nil, fmt.Errorf("epic: chunk secret guid: %w", err)
		}
		if _, err := c.read(16); err != nil { // encryption tag
			return nil, fmt.Errorf("epic: chunk encryption tag: %w", err)
		}
	}
	if c.pos != int(headerSize) {
		return nil, fmt.Errorf("epic: chunk header spans %d bytes, declared %d", c.pos, headerSize)
	}
	end := int(headerSize) + int(compressedSize)
	if end > len(raw) {
		return nil, fmt.Errorf("epic: chunk payload is truncated: %d bytes declared, %d available",
			compressedSize, len(raw)-int(headerSize))
	}
	payload := raw[headerSize:end]

	if chunk.StoredAs&epicChunkStoredEncrypted != 0 {
		return nil, ErrChunkEncrypted
	}
	if chunk.StoredAs&epicChunkStoredCompressed == 0 {
		chunk.Data = payload
		return chunk, nil
	}
	dec, err := zlib.NewReader(bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("epic: chunk payload is not a readable zlib stream: %w", err)
	}
	defer dec.Close()
	// The header states the uncompressed size, so the read is bounded by it plus one: a
	// payload that inflates beyond what it declared is rejected rather than buffered.
	limit := int64(chunk.Uncompressed) + 1
	if chunk.Uncompressed == 0 {
		limit = epicChunkMaxBytes
	}
	data, err := io.ReadAll(io.LimitReader(dec, limit))
	if err != nil {
		return nil, fmt.Errorf("epic: chunk payload unreadable: %w", err)
	}
	if chunk.Uncompressed != 0 && uint32(len(data)) != chunk.Uncompressed {
		return nil, fmt.Errorf("epic: chunk inflated to %d bytes, header declared %d",
			len(data), chunk.Uncompressed)
	}
	chunk.Data = data
	return chunk, nil
}

// epicChunkMaxBytes bounds a chunk whose header states no uncompressed size. Epic pads
// chunks to 1 MiB, so this leaves room for a window slightly over that and no more.
const epicChunkMaxBytes = 8 << 20

// guidHexUpper renders Epic's chunk identifier the way its file names do: four
// upper-case little-endian words concatenated.
func guidHexUpper(guid [4]uint32) string {
	return fmt.Sprintf("%08X%08X%08X%08X", guid[0], guid[1], guid[2], guid[3])
}
