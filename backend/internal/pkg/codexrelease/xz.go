package codexrelease

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"sort"
)

const (
	maxXZIndexBytes = 1 << 20
	maxXZBlocks     = 4096
	maxXZBlockBytes = 64 << 20
	maxXZDictBytes  = 64 << 20
	maxXZTarBytes   = 4 << 30
)

type xzBlock struct {
	offset   int64 // block start inside the .xz member
	unpadded int64 // index "unpadded size": block header + data + check
	size     int64 // uncompressed bytes
	start    int64 // uncompressed position
}

// indexedXZ 是多块 xz 流上的 io.ReaderAt：先读流索引，只下载、解压读到的块，同时只缓存一块。
type indexedXZ struct {
	src    io.ReaderAt
	header []byte
	blocks []xzBlock
	size   int64
	cached int
	buf    []byte
}

func newIndexedXZ(src io.ReaderAt, length int64) (*indexedXZ, error) {
	if length < 32 {
		return nil, ErrInvalidArtifact
	}
	header := make([]byte, 12)
	footer := make([]byte, 12)
	if _, err := src.ReadAt(header, 0); err != nil {
		return nil, err
	}
	if _, err := src.ReadAt(footer, length-12); err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(header, []byte("\xfd7zXZ\x00")) || !crcMatches(header[6:8], header[8:12]) ||
		string(footer[10:]) != "YZ" || !bytes.Equal(footer[8:10], header[6:8]) || !crcMatches(footer[4:10], footer[:4]) {
		return nil, ErrInvalidArtifact
	}
	if _, _, err := xzCheckSize(header[6:8]); err != nil {
		return nil, err
	}
	indexSize := (int64(binary.LittleEndian.Uint32(footer[4:8])) + 1) * 4
	// 最小索引 8 字节（标识、块数、填充、CRC）；更短的连块数都放不下。
	if indexSize < 8 || indexSize > maxXZIndexBytes || indexSize > length-24 {
		return nil, ErrInvalidArtifact
	}
	index := make([]byte, indexSize)
	if _, err := src.ReadAt(index, length-12-indexSize); err != nil {
		return nil, err
	}
	if index[0] != 0 || !crcMatches(index[:indexSize-4], index[indexSize-4:]) {
		return nil, ErrInvalidArtifact
	}
	cursor := 1
	vli := func() int64 {
		value, n := binary.Uvarint(index[cursor : indexSize-4])
		if n <= 0 || value > maxXZTarBytes {
			return -1
		}
		cursor += n
		return int64(value)
	}
	count := vli()
	if count < 1 || count > maxXZBlocks {
		return nil, ErrInvalidArtifact
	}
	x := &indexedXZ{src: src, header: header, cached: -1}
	offset := int64(12)
	for i := int64(0); i < count; i++ {
		block := xzBlock{offset: offset, unpadded: vli(), size: vli(), start: x.size}
		if block.unpadded < 1 || block.unpadded > maxXZBlockBytes || block.size < 1 || block.size > maxXZBlockBytes {
			return nil, ErrInvalidArtifact
		}
		x.blocks = append(x.blocks, block)
		offset += (block.unpadded + 3) &^ 3
		if x.size += block.size; x.size > maxXZTarBytes {
			return nil, ErrInvalidArtifact
		}
	}
	if offset != length-12-indexSize || len(bytes.Trim(index[cursor:indexSize-4], "\x00")) != 0 {
		return nil, ErrInvalidArtifact
	}
	return x, nil
}

func (x *indexedXZ) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, ErrInvalidArtifact
	}
	n := 0
	for n < len(p) {
		at := off + int64(n)
		if at >= x.size {
			return n, io.EOF
		}
		i := sort.Search(len(x.blocks), func(i int) bool { return x.blocks[i].start > at }) - 1
		if i != x.cached {
			if err := x.load(i); err != nil {
				return n, err
			}
		}
		n += copy(p[n:], x.buf[at-x.blocks[i].start:])
	}
	return n, nil
}

// load 读取第 i 块并直接解码，校验块头、LZMA2 字典上限、大小与块校验和。
func (x *indexedXZ) load(i int) error {
	block := x.blocks[i]
	padded := (block.unpadded + 3) &^ 3
	raw := make([]byte, padded)
	if _, err := x.src.ReadAt(raw, block.offset); err != nil {
		return err
	}
	x.cached = -1
	out, err := decodeXZBlock(raw, x.header[6:8], block.unpadded, block.size, x.buf[:0])
	if err != nil {
		return err
	}
	x.buf, x.cached = out, i
	return nil
}

// lzma2DictBytes 按 xz 规范把 LZMA2 字典属性字节换成字节数（40 = 4GiB-1）。
func lzma2DictBytes(prop byte) uint64 {
	if prop >= 40 {
		return 1<<32 - 1
	}
	return uint64(2|prop&1) << (prop/2 + 11)
}

func crcMatches(data, sum []byte) bool {
	return crc32.ChecksumIEEE(data) == binary.LittleEndian.Uint32(sum)
}
