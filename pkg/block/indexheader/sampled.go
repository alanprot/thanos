// Copyright (c) The Thanos Authors.
// Licensed under the Apache License 2.0.

// Experiment: persist the sampled index-header state next to the index-header so a restart
// does not walk the symbols and postings offset tables again. Not for merge.

package indexheader

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/pkg/errors"
	"github.com/prometheus/prometheus/tsdb/encoding"
	"github.com/prometheus/prometheus/tsdb/index"

	"github.com/thanos-io/thanos/pkg/block"
)

const (
	sampledSuffix        = ".sampled"
	sampledMagic         = 0x5A4D504C
	sampledFormatV1      = 1
	sampledInitialBufLen = 16 << 20
	sampledFilePerm      = 0o644
)

// SampledFilename is the sidecar written next to block.IndexHeaderFilename.
const SampledFilename = block.IndexHeaderFilename + sampledSuffix

// SampledEnabled switches the sidecar on. Experiment only; would be a bucket-store flag.
var SampledEnabled = false

var errSampledMismatch = errors.New("sampled index-header does not match index-header")

// loadWithSidecar fills r from the sidecar when it matches the mmapped header, otherwise runs the
// full walk and rewrites the sidecar.
func (r *BinaryReader) loadWithSidecar(path string) error {
	start := time.Now()
	defer func() { r.metrics.loadDuration.Observe(time.Since(start).Seconds()) }()

	if err := r.readHeaderAndTOC(); err != nil {
		return err
	}
	if r.indexVersion == index.FormatV1 {
		return r.initSampled()
	}
	if buf, err := os.ReadFile(path); err == nil {
		if err := r.decodeSampled(buf); err == nil {
			return nil
		}
		r.postings = map[string]*postingValueOffsets{}
		r.nameSymbols = nil
	}
	_ = os.Remove(path)
	if err := r.initSampled(); err != nil {
		return err
	}
	// A failed write only costs the next restart a full walk.
	_ = writeFileAtomic(path, r.encodeSampled())
	return nil
}

// headerTOCCRC is the checksum stored in the header's TOC; it binds a sidecar to one header file.
func (r *BinaryReader) headerTOCCRC() uint32 {
	return binary.BigEndian.Uint32(r.b.Range(r.b.Len()-crc32.Size, r.b.Len()))
}

func (r *BinaryReader) encodeSampled() []byte {
	e := encoding.Encbuf{B: make([]byte, 0, sampledInitialBufLen)}
	e.PutBE32(sampledMagic)
	e.PutByte(sampledFormatV1)
	e.PutBE64(uint64(r.b.Len()))
	e.PutBE32(r.headerTOCCRC())
	e.PutBE32int(r.postingOffsetsInMemSampling)
	e.PutByte(byte(r.indexVersion))

	off, offs, seen := r.symbols.SampledOffsets()
	e.PutUvarint(off)
	e.PutUvarint(seen)
	e.PutUvarint(len(offs))
	prev := 0
	for _, o := range offs {
		e.PutUvarint(o - prev)
		prev = o
	}

	names := make([]string, 0, len(r.postings))
	for n := range r.postings {
		names = append(names, n)
	}
	sort.Strings(names)
	e.PutUvarint(len(names))
	for _, n := range names {
		p := r.postings[n]
		e.PutUvarintStr(n)
		e.PutVarint64(p.lastValOffset)
		e.PutUvarint(len(p.offsets))
		prevOff := 0
		for _, o := range p.offsets {
			e.PutUvarintStr(o.value)
			e.PutUvarint(o.tableOff - prevOff)
			prevOff = o.tableOff
		}
	}

	keys := make([]uint32, 0, len(r.nameSymbols))
	for k := range r.nameSymbols {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	e.PutUvarint(len(keys))
	for _, k := range keys {
		e.PutUvarint32(k)
		e.PutUvarintStr(r.nameSymbols[k])
	}

	e.PutBE32(crc32.Checksum(e.Get(), castagnoliTable))
	return e.Get()
}

func (r *BinaryReader) decodeSampled(buf []byte) error {
	if len(buf) < crc32.Size {
		return errSampledMismatch
	}
	body := buf[:len(buf)-crc32.Size]
	if crc32.Checksum(body, castagnoliTable) != binary.BigEndian.Uint32(buf[len(body):]) {
		return errSampledMismatch
	}
	d := encoding.Decbuf{B: body}
	if d.Be32() != sampledMagic || d.Byte() != sampledFormatV1 ||
		d.Be64() != uint64(r.b.Len()) || d.Be32() != r.headerTOCCRC() ||
		d.Be32int() != r.postingOffsetsInMemSampling || int(d.Byte()) != r.indexVersion {
		return errSampledMismatch
	}

	off, seen, n := d.Uvarint(), d.Uvarint(), d.Uvarint()
	offs := make([]int, n)
	prev := 0
	for i := range offs {
		prev += d.Uvarint()
		offs[i] = prev
	}

	numNames := d.Uvarint()
	postings := make(map[string]*postingValueOffsets, numNames)
	for i := 0; i < numNames && d.Err() == nil; i++ {
		name := d.UvarintStr()
		p := &postingValueOffsets{lastValOffset: d.Varint64()}
		p.offsets = make([]postingOffset, d.Uvarint())
		prevOff := 0
		for j := range p.offsets {
			p.offsets[j].value = d.UvarintStr()
			prevOff += d.Uvarint()
			p.offsets[j].tableOff = prevOff
		}
		postings[name] = p
	}

	numSyms := d.Uvarint()
	nameSymbols := make(map[uint32]string, numSyms)
	for i := 0; i < numSyms && d.Err() == nil; i++ {
		k := d.Uvarint32()
		nameSymbols[k] = d.UvarintStr()
	}
	if d.Err() != nil {
		return errors.Wrap(d.Err(), "decode sampled index-header")
	}
	if d.Len() != 0 {
		return errSampledMismatch
	}

	r.symbols = index.NewSymbolsFromOffsets(r.b, r.indexVersion, off, offs, seen)
	r.postings = postings
	r.nameSymbols = nameSymbols
	r.dec = &index.Decoder{LookupSymbol: r.LookupSymbol}
	return nil
}

func writeFileAtomic(path string, buf []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, sampledFilePerm)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
