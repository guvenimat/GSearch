package search

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
)

const (
	walMagic      = "GSWAL001"
	walHeaderSize = 8
	opPut         = 1
	opDelete      = 2
)

type operation struct {
	kind   byte
	id     string
	source []byte
}

type wal struct {
	file *os.File
	size int64
}

func createWAL(path string) (*wal, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	w := &wal{file: file}
	if err := w.write([]byte(walMagic)); err != nil {
		file.Close()
		return nil, err
	}
	return w, nil
}

func openWAL(path string) (*wal, []operation, int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(data) < len(walMagic) || string(data[:len(walMagic)]) != walMagic {
		return nil, nil, 0, fmt.Errorf("%w: %s is not a WAL file", errCorrupt, path)
	}
	ops, valid := decodeWAL(data[len(walMagic):])
	size := int64(len(walMagic) + valid)
	dropped := int64(len(data)) - size

	file, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, 0, err
	}
	if dropped > 0 {
		if err = file.Truncate(size); err == nil {
			err = file.Sync()
		}
	}
	if err == nil {
		_, err = file.Seek(size, 0)
	}
	if err != nil {
		file.Close()
		return nil, nil, 0, err
	}
	return &wal{file: file, size: size}, ops, dropped, nil
}

func (w *wal) append(ops []operation) error {
	var out []byte
	for _, op := range ops {
		start := len(out)
		out = append(out, make([]byte, walHeaderSize)...)
		out = append(out, op.kind)
		out = appendBytes(out, op.id)
		out = append(out, op.source...)
		payload := out[start+walHeaderSize:]
		binary.LittleEndian.PutUint32(out[start:], uint32(len(payload)))
		binary.LittleEndian.PutUint32(out[start+4:], crc32.ChecksumIEEE(payload))
	}
	return w.write(out)
}

func (w *wal) write(data []byte) error {
	if _, err := w.file.Write(data); err != nil {
		return err
	}
	w.size += int64(len(data))
	return w.file.Sync()
}

func (w *wal) empty() bool {
	return w.size == int64(len(walMagic))
}

func decodeWAL(data []byte) ([]operation, int) {
	var ops []operation
	offset := 0
	for len(data)-offset > walHeaderSize {
		header := data[offset:]
		length := uint64(binary.LittleEndian.Uint32(header))
		if length == 0 || length > uint64(len(header)-walHeaderSize) {
			break
		}
		payload := header[walHeaderSize : walHeaderSize+length]
		if crc32.ChecksumIEEE(payload) != binary.LittleEndian.Uint32(header[4:]) {
			break
		}
		r := &reader{data: payload[1:]}
		op := operation{kind: payload[0], id: string(r.bytes())}
		if r.failed || (op.kind != opPut && op.kind != opDelete) {
			break
		}
		op.source = r.data
		ops = append(ops, op)
		offset += walHeaderSize + int(length)
	}
	return ops, offset
}
