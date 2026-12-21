package wallet

import (
	"errors"
)

// A deliberately tiny protobuf wire-format encoder/decoder. The service only
// ever builds one transaction shape (a Cosmos SDK TxRaw carrying a THORChain
// MsgDeposit), so hand-encoding it avoids pulling in the whole Cosmos SDK.

const (
	wireVarint = 0
	wireBytes  = 2
)

type pbuf struct{ b []byte }

func (p *pbuf) varint(v uint64) {
	for v >= 0x80 {
		p.b = append(p.b, byte(v)|0x80)
		v >>= 7
	}
	p.b = append(p.b, byte(v))
}

func (p *pbuf) tag(field int, wire int) { p.varint(uint64(field)<<3 | uint64(wire)) }

// bytesField writes a length-delimited field. Like proto3, empty values are omitted.
func (p *pbuf) bytesField(field int, v []byte) {
	if len(v) == 0 {
		return
	}
	p.rawBytesField(field, v)
}

// rawBytesField writes a length-delimited field even when it is empty.
func (p *pbuf) rawBytesField(field int, v []byte) {
	p.tag(field, wireBytes)
	p.varint(uint64(len(v)))
	p.b = append(p.b, v...)
}

func (p *pbuf) stringField(field int, v string) { p.bytesField(field, []byte(v)) }

func (p *pbuf) uintField(field int, v uint64) {
	if v == 0 {
		return
	}
	p.tag(field, wireVarint)
	p.varint(v)
}

// pfield is one decoded protobuf field.
type pfield struct {
	num    int
	wire   int
	varint uint64
	data   []byte
}

func readVarint(b []byte) (uint64, int, error) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * uint(i))
		if b[i] < 0x80 {
			return v, i + 1, nil
		}
	}
	return 0, 0, errors.New("protobuf: bad varint")
}

func parseFields(b []byte) ([]pfield, error) {
	var out []pfield
	for len(b) > 0 {
		key, n, err := readVarint(b)
		if err != nil {
			return nil, err
		}
		b = b[n:]
		f := pfield{num: int(key >> 3), wire: int(key & 7)}
		switch f.wire {
		case wireVarint:
			v, n, err := readVarint(b)
			if err != nil {
				return nil, err
			}
			f.varint = v
			b = b[n:]
		case wireBytes:
			l, n, err := readVarint(b)
			if err != nil {
				return nil, err
			}
			b = b[n:]
			if uint64(len(b)) < l {
				return nil, errors.New("protobuf: truncated field")
			}
			f.data = b[:l]
			b = b[l:]
		default:
			return nil, errors.New("protobuf: unsupported wire type")
		}
		out = append(out, f)
	}
	return out, nil
}

func firstField(fs []pfield, num int) (pfield, bool) {
	for _, f := range fs {
		if f.num == num {
			return f, true
		}
	}
	return pfield{}, false
}
