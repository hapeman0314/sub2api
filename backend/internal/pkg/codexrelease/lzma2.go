package codexrelease

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
	"hash/crc64"
)

const (
	lzmaNumStates        = 12
	lzmaPosStatesMax     = 16
	lzmaNumLenToPos      = 4
	lzmaMatchMinLen      = 2
	lzmaNumAlignBits     = 4
	lzmaStartPosModel    = 4
	lzmaEndPosModel      = 14
	lzmaNumFullDistances = 1 << (lzmaEndPosModel / 2)
	lzmaBitModelTotal    = 2048
	lzmaNumMoveBits      = 5
	lzmaProbInit         = lzmaBitModelTotal / 2
	lzmaTopValue         = 1 << 24
)

var xzCRC64Table = crc64.MakeTable(crc64.ECMA)

type xzBlockHeader struct {
	headerSize       int
	hasCompressed    bool
	compressedSize   int64
	hasUncompressed  bool
	uncompressedSize int64
	dictSize         uint64
}

func parseXZBlockHeader(block []byte) (xzBlockHeader, error) {
	// 标志低 2 位是过滤器数减一（必须 0：只一个），中间 4 位保留（必须 0）。
	if len(block) < 8 || block[0] == 0 || block[1]&0x3f != 0 {
		return xzBlockHeader{}, ErrInvalidArtifact
	}
	size := (int(block[0]) + 1) * 4
	if size > len(block) {
		return xzBlockHeader{}, ErrInvalidArtifact
	}
	if !crcMatches(block[:size-4], block[size-4:size]) {
		return xzBlockHeader{}, ErrInvalidArtifact
	}
	header, cursor := block[:size-4], 2
	failed := false
	vli := func() uint64 {
		if failed || cursor >= len(header) {
			failed = true
			return 0
		}
		value, n := binary.Uvarint(header[cursor:])
		if n <= 0 {
			failed = true
			return 0
		}
		cursor += n
		return value
	}
	info := xzBlockHeader{headerSize: size}
	if block[1]&0x40 != 0 {
		v := vli()
		if failed || v > maxXZBlockBytes {
			return xzBlockHeader{}, ErrInvalidArtifact
		}
		info.hasCompressed = true
		info.compressedSize = int64(v)
	}
	if block[1]&0x80 != 0 {
		v := vli()
		if failed || v > maxXZBlockBytes {
			return xzBlockHeader{}, ErrInvalidArtifact
		}
		info.hasUncompressed = true
		info.uncompressedSize = int64(v)
	}
	id, propsSize := vli(), vli()
	if failed || id != 0x21 || propsSize != 1 || cursor >= len(header) {
		return xzBlockHeader{}, ErrInvalidArtifact
	}
	prop := header[cursor]
	cursor++
	if prop > 40 {
		return xzBlockHeader{}, ErrInvalidArtifact
	}
	dictSize := lzma2DictBytes(prop)
	if dictSize > maxXZDictBytes {
		return xzBlockHeader{}, ErrInvalidArtifact
	}
	if len(bytes.Trim(header[cursor:], "\x00")) != 0 {
		return xzBlockHeader{}, ErrInvalidArtifact
	}
	info.dictSize = dictSize
	return info, nil
}

func xzCheckSize(headerFlags []byte) (int, byte, error) {
	if len(headerFlags) != 2 || headerFlags[0] != 0 || headerFlags[1]&0xf0 != 0 {
		return 0, 0, ErrInvalidArtifact
	}
	checkType := headerFlags[1] & 0x0f
	switch checkType {
	case 0x00:
		return 0, checkType, nil
	case 0x01:
		return 4, checkType, nil
	case 0x04:
		return 8, checkType, nil
	case 0x0a:
		return 32, checkType, nil
	default:
		return 0, 0, ErrInvalidArtifact
	}
}

func verifyXZCheck(checkType byte, data, expected []byte) bool {
	switch checkType {
	case 0x00:
		return len(expected) == 0
	case 0x01:
		return len(expected) == 4 && crc32.ChecksumIEEE(data) == binary.LittleEndian.Uint32(expected)
	case 0x04:
		return len(expected) == 8 && crc64.Checksum(data, xzCRC64Table) == binary.LittleEndian.Uint64(expected)
	case 0x0a:
		if len(expected) != 32 {
			return false
		}
		sum := sha256.Sum256(data)
		return bytes.Equal(sum[:], expected)
	default:
		return false
	}
}

// decodeXZBlock 解码单个 LZMA2 XZ 块，校验块头、压缩/解压大小、块填充和块校验和。
func decodeXZBlock(block, headerFlags []byte, expectedUnpadded, expectedUncompressed int64, dst []byte) ([]byte, error) {
	checkSize, checkType, err := xzCheckSize(headerFlags)
	if err != nil {
		return nil, err
	}
	hdr, err := parseXZBlockHeader(block)
	if err != nil {
		return nil, err
	}
	if hdr.hasUncompressed && hdr.uncompressedSize != expectedUncompressed {
		return nil, ErrInvalidArtifact
	}
	out, compLen, err := decodeLZMA2(block[hdr.headerSize:], hdr.dictSize, expectedUncompressed, dst)
	if err != nil {
		return nil, err
	}
	if int64(len(out)) != expectedUncompressed {
		return nil, ErrInvalidArtifact
	}
	if hdr.hasCompressed && int64(compLen) != hdr.compressedSize {
		return nil, ErrInvalidArtifact
	}
	unpadded := int64(hdr.headerSize) + int64(compLen) + int64(checkSize)
	if unpadded != expectedUnpadded {
		return nil, ErrInvalidArtifact
	}
	padLen := (4 - (compLen % 4)) % 4
	padStart := hdr.headerSize + compLen
	checkStart := padStart + padLen
	if checkStart+checkSize != len(block) {
		return nil, ErrInvalidArtifact
	}
	if len(bytes.Trim(block[padStart:checkStart], "\x00")) != 0 {
		return nil, ErrInvalidArtifact
	}
	if !verifyXZCheck(checkType, out, block[checkStart:checkStart+checkSize]) {
		return nil, ErrInvalidArtifact
	}
	return out, nil
}

type lzmaRangeDecoder struct {
	data     []byte
	pos      int
	rangeVal uint32
	code     uint32
}

func (r *lzmaRangeDecoder) init(data []byte) error {
	if len(data) < 5 || data[0] != 0 {
		return ErrInvalidArtifact
	}
	r.data = data
	r.pos = 5
	r.rangeVal = 0xffffffff
	r.code = binary.BigEndian.Uint32(data[1:5])
	return nil
}

func (r *lzmaRangeDecoder) normalize() error {
	if r.rangeVal < lzmaTopValue {
		if r.pos >= len(r.data) {
			return ErrInvalidArtifact
		}
		r.rangeVal <<= 8
		r.code = (r.code << 8) | uint32(r.data[r.pos])
		r.pos++
	}
	return nil
}

func (r *lzmaRangeDecoder) decodeBit(prob *uint16) (uint32, error) {
	bound := (r.rangeVal >> 11) * uint32(*prob)
	if r.code < bound {
		r.rangeVal = bound
		*prob += (lzmaBitModelTotal - *prob) >> lzmaNumMoveBits
		if err := r.normalize(); err != nil {
			return 0, err
		}
		return 0, nil
	}
	r.rangeVal -= bound
	r.code -= bound
	*prob -= *prob >> lzmaNumMoveBits
	if err := r.normalize(); err != nil {
		return 0, err
	}
	return 1, nil
}

func (r *lzmaRangeDecoder) decodeDirectBits(numBits int) (uint32, error) {
	var res uint32
	for i := 0; i < numBits; i++ {
		r.rangeVal >>= 1
		r.code -= r.rangeVal
		t := uint32(0) - (r.code >> 31)
		r.code += r.rangeVal & t
		res = (res << 1) | (1 - (t & 1))
		if err := r.normalize(); err != nil {
			return 0, err
		}
	}
	return res, nil
}

func (r *lzmaRangeDecoder) bitTreeDecode(probs []uint16, numBits int) (uint32, error) {
	m := uint32(1)
	for i := 0; i < numBits; i++ {
		bit, err := r.decodeBit(&probs[m])
		if err != nil {
			return 0, err
		}
		m = (m << 1) | bit
	}
	return m - (1 << numBits), nil
}

func (r *lzmaRangeDecoder) reverseBitTreeDecode(probs []uint16, numBits int) (uint32, error) {
	m := uint32(1)
	var sym uint32
	for i := 0; i < numBits; i++ {
		bit, err := r.decodeBit(&probs[m])
		if err != nil {
			return 0, err
		}
		m = (m << 1) | bit
		sym |= bit << i
	}
	return sym, nil
}

type lzmaLenDecoder struct {
	choice  uint16
	choice2 uint16
	low     [lzmaPosStatesMax][8]uint16
	mid     [lzmaPosStatesMax][8]uint16
	high    [256]uint16
}

func (d *lzmaLenDecoder) reset() {
	d.choice = lzmaProbInit
	d.choice2 = lzmaProbInit
	for i := range d.low {
		for j := range d.low[i] {
			d.low[i][j] = lzmaProbInit
			d.mid[i][j] = lzmaProbInit
		}
	}
	for i := range d.high {
		d.high[i] = lzmaProbInit
	}
}

func (d *lzmaLenDecoder) decode(rd *lzmaRangeDecoder, posState uint32) (uint32, error) {
	bit, err := rd.decodeBit(&d.choice)
	if err != nil {
		return 0, err
	}
	if bit == 0 {
		return rd.bitTreeDecode(d.low[posState][:], 3)
	}
	bit, err = rd.decodeBit(&d.choice2)
	if err != nil {
		return 0, err
	}
	if bit == 0 {
		v, err := rd.bitTreeDecode(d.mid[posState][:], 3)
		return v + 8, err
	}
	v, err := rd.bitTreeDecode(d.high[:], 8)
	return v + 16, err
}

type lzmaState struct {
	lc, lp, pb   uint
	posStateMask uint32
	lpMask       uint32

	state                  uint32
	rep0, rep1, rep2, rep3 uint32

	isMatch         [lzmaNumStates][lzmaPosStatesMax]uint16
	isRep           [lzmaNumStates]uint16
	isRepG0         [lzmaNumStates]uint16
	isRepG1         [lzmaNumStates]uint16
	isRepG2         [lzmaNumStates]uint16
	isRep0Long      [lzmaNumStates][lzmaPosStatesMax]uint16
	posSlotDecoder  [lzmaNumLenToPos][64]uint16
	posDecoders     [1 + lzmaNumFullDistances - lzmaEndPosModel]uint16
	posAlignDecoder [1 << lzmaNumAlignBits]uint16
	lenDecoder      lzmaLenDecoder
	repLenDecoder   lzmaLenDecoder
	litProbs        []uint16
}

func (s *lzmaState) setProps(prop byte) error {
	if prop >= 225 {
		return ErrInvalidArtifact
	}
	lc := uint(prop % 9)
	rem := prop / 9
	lp := uint(rem % 5)
	pb := uint(rem / 5)
	if lc+lp > 4 {
		return ErrInvalidArtifact
	}
	s.lc, s.lp, s.pb = lc, lp, pb
	s.posStateMask = (1 << pb) - 1
	s.lpMask = (1 << lp) - 1
	need := 0x300 << (lc + lp)
	if len(s.litProbs) != need {
		s.litProbs = make([]uint16, need)
	}
	return nil
}

func (s *lzmaState) resetState() {
	s.state = 0
	s.rep0, s.rep1, s.rep2, s.rep3 = 0, 0, 0, 0
	for i := range s.isMatch {
		for j := range s.isMatch[i] {
			s.isMatch[i][j] = lzmaProbInit
			s.isRep0Long[i][j] = lzmaProbInit
		}
		s.isRep[i] = lzmaProbInit
		s.isRepG0[i] = lzmaProbInit
		s.isRepG1[i] = lzmaProbInit
		s.isRepG2[i] = lzmaProbInit
	}
	for i := range s.posSlotDecoder {
		for j := range s.posSlotDecoder[i] {
			s.posSlotDecoder[i][j] = lzmaProbInit
		}
	}
	for i := range s.posDecoders {
		s.posDecoders[i] = lzmaProbInit
	}
	for i := range s.posAlignDecoder {
		s.posAlignDecoder[i] = lzmaProbInit
	}
	s.lenDecoder.reset()
	s.repLenDecoder.reset()
	for i := range s.litProbs {
		s.litProbs[i] = lzmaProbInit
	}
}

func decodeLZMA2(src []byte, dictSize uint64, maxOut int64, dst []byte) ([]byte, int, error) {
	if maxOut < 0 || maxOut > maxXZBlockBytes {
		return nil, 0, ErrInvalidArtifact
	}
	out := dst[:0]
	if cap(out) < int(maxOut) {
		out = make([]byte, 0, maxOut)
	}
	var st lzmaState
	needDictReset := true
	needProps := true
	dictStart := 0
	pos := 0

	for {
		if pos >= len(src) {
			return nil, 0, ErrInvalidArtifact
		}
		ctrl := src[pos]
		pos++
		if ctrl == 0x00 {
			return out, pos, nil
		}
		if ctrl == 0x01 || ctrl == 0x02 {
			if ctrl == 0x01 {
				dictStart = len(out)
				needDictReset = false
			} else if needDictReset {
				return nil, 0, ErrInvalidArtifact
			}
			if pos+2 > len(src) {
				return nil, 0, ErrInvalidArtifact
			}
			uncompSize := int(binary.BigEndian.Uint16(src[pos:pos+2])) + 1
			pos += 2
			if pos+uncompSize > len(src) || int64(len(out)+uncompSize) > maxOut {
				return nil, 0, ErrInvalidArtifact
			}
			out = append(out, src[pos:pos+uncompSize]...)
			pos += uncompSize
			continue
		}
		if ctrl < 0x80 {
			return nil, 0, ErrInvalidArtifact
		}
		if pos+4 > len(src) {
			return nil, 0, ErrInvalidArtifact
		}
		uncompSize := ((int(ctrl&0x1f) << 16) | int(binary.BigEndian.Uint16(src[pos:pos+2]))) + 1
		compSize := int(binary.BigEndian.Uint16(src[pos+2:pos+4])) + 1
		pos += 4

		mode := (ctrl >> 5) & 3
		if mode == 3 {
			dictStart = len(out)
			needDictReset = false
		} else if needDictReset {
			return nil, 0, ErrInvalidArtifact
		}
		if mode >= 2 {
			if pos >= len(src) {
				return nil, 0, ErrInvalidArtifact
			}
			if err := st.setProps(src[pos]); err != nil {
				return nil, 0, err
			}
			pos++
			st.resetState()
			needProps = false
		} else {
			if needProps {
				return nil, 0, ErrInvalidArtifact
			}
			if mode == 1 {
				st.resetState()
			}
		}
		if pos+compSize > len(src) || int64(len(out)+uncompSize) > maxOut {
			return nil, 0, ErrInvalidArtifact
		}
		var err error
		out, err = st.decodeChunk(src[pos:pos+compSize], out, dictStart, dictSize, len(out)+uncompSize)
		if err != nil {
			return nil, 0, err
		}
		pos += compSize
	}
}

func (s *lzmaState) decodeChunk(chunk []byte, out []byte, dictStart int, dictSize uint64, targetLen int) ([]byte, error) {
	var rd lzmaRangeDecoder
	if err := rd.init(chunk); err != nil {
		return nil, err
	}
	for len(out) < targetLen {
		dictPos := uint32(len(out) - dictStart)
		posState := dictPos & s.posStateMask
		bit, err := rd.decodeBit(&s.isMatch[s.state][posState])
		if err != nil {
			return nil, err
		}
		if bit == 0 {
			var prev byte
			if len(out) > dictStart {
				prev = out[len(out)-1]
			}
			litIdx := ((dictPos & s.lpMask) << s.lc) | (uint32(prev) >> (8 - s.lc))
			sub := s.litProbs[litIdx*0x300 : (litIdx+1)*0x300]
			var sym byte
			if s.state < 7 {
				sym, err = decodeNormalLiteral(&rd, sub)
			} else {
				hist := len(out) - dictStart
				if uint64(s.rep0) >= dictSize || int(s.rep0) >= hist {
					return nil, ErrInvalidArtifact
				}
				matchByte := out[len(out)-int(s.rep0)-1]
				sym, err = decodeMatchedLiteral(&rd, sub, matchByte)
			}
			if err != nil {
				return nil, err
			}
			out = append(out, sym)
			switch {
			case s.state < 4:
				s.state = 0
			case s.state < 10:
				s.state -= 3
			default:
				s.state -= 6
			}
			continue
		}

		var matchLen uint32
		isRep, err := rd.decodeBit(&s.isRep[s.state])
		if err != nil {
			return nil, err
		}
		if isRep == 0 {
			s.rep3, s.rep2, s.rep1 = s.rep2, s.rep1, s.rep0
			l, err := s.lenDecoder.decode(&rd, posState)
			if err != nil {
				return nil, err
			}
			matchLen = l + lzmaMatchMinLen
			if s.state < 7 {
				s.state = 7
			} else {
				s.state = 10
			}
			lenToPos := l
			if lenToPos >= lzmaNumLenToPos {
				lenToPos = lzmaNumLenToPos - 1
			}
			posSlot, err := rd.bitTreeDecode(s.posSlotDecoder[lenToPos][:], 6)
			if err != nil {
				return nil, err
			}
			if posSlot < lzmaStartPosModel {
				s.rep0 = posSlot
			} else {
				numDirectBits := int((posSlot >> 1) - 1)
				dist := (2 | (posSlot & 1)) << numDirectBits
				if posSlot < lzmaEndPosModel {
					rev, err := rd.reverseBitTreeDecode(s.posDecoders[dist-posSlot:], numDirectBits)
					if err != nil {
						return nil, err
					}
					dist += rev
				} else {
					direct, err := rd.decodeDirectBits(numDirectBits - lzmaNumAlignBits)
					if err != nil {
						return nil, err
					}
					align, err := rd.reverseBitTreeDecode(s.posAlignDecoder[:], lzmaNumAlignBits)
					if err != nil {
						return nil, err
					}
					dist += (direct << lzmaNumAlignBits) + align
				}
				s.rep0 = dist
			}
		} else {
			isRepG0, err := rd.decodeBit(&s.isRepG0[s.state])
			if err != nil {
				return nil, err
			}
			if isRepG0 == 0 {
				isRep0Long, err := rd.decodeBit(&s.isRep0Long[s.state][posState])
				if err != nil {
					return nil, err
				}
				if isRep0Long == 0 {
					if s.state < 7 {
						s.state = 9
					} else {
						s.state = 11
					}
					hist := len(out) - dictStart
					if uint64(s.rep0) >= dictSize || int(s.rep0) >= hist {
						return nil, ErrInvalidArtifact
					}
					out = append(out, out[len(out)-int(s.rep0)-1])
					continue
				}
			} else {
				var dist uint32
				isRepG1, err := rd.decodeBit(&s.isRepG1[s.state])
				if err != nil {
					return nil, err
				}
				if isRepG1 == 0 {
					dist = s.rep1
				} else {
					isRepG2, err := rd.decodeBit(&s.isRepG2[s.state])
					if err != nil {
						return nil, err
					}
					if isRepG2 == 0 {
						dist = s.rep2
					} else {
						dist = s.rep3
						s.rep3 = s.rep2
					}
					s.rep2 = s.rep1
				}
				s.rep1 = s.rep0
				s.rep0 = dist
			}
			l, err := s.repLenDecoder.decode(&rd, posState)
			if err != nil {
				return nil, err
			}
			matchLen = l + lzmaMatchMinLen
			if s.state < 7 {
				s.state = 8
			} else {
				s.state = 11
			}
		}

		hist := len(out) - dictStart
		if uint64(s.rep0) >= dictSize || int(s.rep0) >= hist {
			return nil, ErrInvalidArtifact
		}
		if len(out)+int(matchLen) > targetLen {
			return nil, ErrInvalidArtifact
		}
		srcPos := len(out) - int(s.rep0) - 1
		for i := uint32(0); i < matchLen; i++ {
			out = append(out, out[srcPos+int(i)])
		}
	}
	if rd.code != 0 || rd.pos != len(chunk) {
		return nil, ErrInvalidArtifact
	}
	return out, nil
}

func decodeNormalLiteral(rd *lzmaRangeDecoder, sub []uint16) (byte, error) {
	sym := uint32(1)
	for sym < 0x100 {
		bit, err := rd.decodeBit(&sub[sym])
		if err != nil {
			return 0, err
		}
		sym = (sym << 1) | bit
	}
	return byte(sym), nil
}

func decodeMatchedLiteral(rd *lzmaRangeDecoder, sub []uint16, matchByte byte) (byte, error) {
	sym := uint32(1)
	for sym < 0x100 {
		matchBit := (uint32(matchByte) >> 7) & 1
		matchByte <<= 1
		bit, err := rd.decodeBit(&sub[((1+matchBit)<<8)+sym])
		if err != nil {
			return 0, err
		}
		sym = (sym << 1) | bit
		if matchBit != bit {
			for sym < 0x100 {
				bit, err := rd.decodeBit(&sub[sym])
				if err != nil {
					return 0, err
				}
				sym = (sym << 1) | bit
			}
			break
		}
	}
	return byte(sym), nil
}
