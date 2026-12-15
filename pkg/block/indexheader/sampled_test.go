// Copyright (c) The Thanos Authors.
// Licensed under the Apache License 2.0.

package indexheader

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/go-kit/log"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/index"
	"github.com/thanos-io/objstore/providers/filesystem"

	"github.com/thanos-io/thanos/pkg/block"
)

const (
	sampledTestULID   = "01KZZZZZZZZZZZZZZZZZZZZZZZ"
	sampledTestSeries = 20000
	sampledTestJobs   = 7
	sampledTestProbe  = 97
)

// writeSampledTestBlock builds a synthetic index and its index-header and returns the sync dir.
func writeSampledTestBlock(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	id := ulid.MustParse(sampledTestULID)
	bdir := filepath.Join(root, "bkt", id.String())
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		t.Fatal(err)
	}

	series := make([]labels.Labels, sampledTestSeries)
	syms := map[string]struct{}{}
	for i := range series {
		series[i] = labels.FromStrings(
			"__name__", fmt.Sprintf("metric_%03d", i%113),
			"id", fmt.Sprintf("%08x", i*2654435761%(1<<32)),
			"job", fmt.Sprintf("job_%d", i%sampledTestJobs),
		)
		series[i].Range(func(l labels.Label) { syms[l.Name], syms[l.Value] = struct{}{}, struct{}{} })
	}
	sort.Slice(series, func(i, j int) bool { return labels.Compare(series[i], series[j]) < 0 })
	sorted := make([]string, 0, len(syms))
	for s := range syms {
		sorted = append(sorted, s)
	}
	sort.Strings(sorted)

	w, err := index.NewWriter(ctx, filepath.Join(bdir, block.IndexFilename))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sorted {
		if err := w.AddSymbol(s); err != nil {
			t.Fatal(err)
		}
	}
	for i, ls := range series {
		if err := w.AddSeries(storage.SeriesRef(i), ls); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	bkt, err := filesystem.NewBucket(filepath.Join(root, "bkt"))
	if err != nil {
		t.Fatal(err)
	}
	sync := filepath.Join(root, "sync")
	hdr := filepath.Join(sync, id.String(), block.IndexHeaderFilename)
	if err := os.MkdirAll(filepath.Dir(hdr), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBinary(ctx, bkt, id, hdr, prometheus.NewHistogram(prometheus.HistogramOpts{Name: "test"})); err != nil {
		t.Fatal(err)
	}
	return sync
}

func openForTest(t *testing.T, dir string, sidecar bool, sampling int) *BinaryReader {
	t.Helper()
	SampledEnabled = sidecar
	t.Cleanup(func() { SampledEnabled = false })
	br, err := NewBinaryReader(context.Background(), log.NewNopLogger(), nil, dir, ulid.MustParse(sampledTestULID), sampling, NewBinaryReaderMetrics(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = br.Close() })
	return br
}

func assertSameReader(t *testing.T, want, got *BinaryReader) {
	t.Helper()
	if !reflect.DeepEqual(want.toc, got.toc) || want.indexVersion != got.indexVersion || want.indexLastPostingEnd != got.indexLastPostingEnd {
		t.Fatal("header/TOC differ")
	}
	wo, woffs, ws := want.symbols.SampledOffsets()
	gotOff, goffs, gs := got.symbols.SampledOffsets()
	if wo != gotOff || ws != gs || !reflect.DeepEqual(woffs, goffs) {
		t.Fatal("symbol offsets differ")
	}
	if !reflect.DeepEqual(want.postings, got.postings) {
		t.Fatal("postings samples differ")
	}
	if !reflect.DeepEqual(want.nameSymbols, got.nameSymbols) {
		t.Fatal("nameSymbols differ")
	}

	names, err := want.LabelNames()
	if err != nil {
		t.Fatal(err)
	}
	gotNames, _ := got.LabelNames()
	if !reflect.DeepEqual(names, gotNames) {
		t.Fatal("LabelNames differ")
	}
	for _, n := range names {
		vals, err := want.LabelValues(n)
		if err != nil {
			t.Fatal(err)
		}
		gotVals, err := got.LabelValues(n)
		if err != nil || !reflect.DeepEqual(vals, gotVals) {
			t.Fatalf("LabelValues(%s) differ", n)
		}
		probe := []string{vals[0], vals[len(vals)-1], "zzzz-absent"}
		for i := 0; i < len(vals); i += sampledTestProbe {
			probe = append(probe, vals[i])
		}
		for _, v := range probe {
			wr, werr := want.PostingsOffset(n, v)
			gr, gerr := got.PostingsOffset(n, v)
			if wr != gr || (werr == nil) != (gerr == nil) {
				t.Fatalf("PostingsOffset(%s,%s) differ", n, v)
			}
		}
	}
	for _, o := range []uint32{0, 1, 31, 32, 33, 1000} {
		wsym, werr := want.LookupSymbol(context.Background(), o)
		gsym, gerr := got.LookupSymbol(context.Background(), o)
		if wsym != gsym || (werr == nil) != (gerr == nil) {
			t.Fatalf("LookupSymbol(%d) differ", o)
		}
	}
}

func TestSampledRoundTrip(t *testing.T) {
	dir := writeSampledTestBlock(t)
	sidecar := filepath.Join(dir, sampledTestULID, SampledFilename)

	for _, sampling := range []int{1, 32, 64} {
		_ = os.Remove(sidecar)
		full := openForTest(t, dir, false, sampling)

		first := openForTest(t, dir, true, sampling)
		if _, err := os.Stat(sidecar); err != nil {
			t.Fatalf("sampling=%d: sidecar not written: %v", sampling, err)
		}
		assertSameReader(t, full, first)
		assertSameReader(t, full, openForTest(t, dir, true, sampling))
	}
}

func TestSampledInvalidation(t *testing.T) {
	dir := writeSampledTestBlock(t)
	sidecar := filepath.Join(dir, sampledTestULID, SampledFilename)
	full := openForTest(t, dir, false, 32)
	_ = openForTest(t, dir, true, 32)
	good, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}

	corrupt := map[string]func([]byte) []byte{
		"flipped payload byte": func(b []byte) []byte { c := append([]byte(nil), b...); c[len(c)/2] ^= 0xFF; return c },
		"truncated":            func(b []byte) []byte { return b[:len(b)/3] },
		"empty":                func([]byte) []byte { return nil },
		"wrong header size":    func(b []byte) []byte { c := append([]byte(nil), b...); c[12] ^= 1; return c },
	}
	for name, mutate := range corrupt {
		if err := os.WriteFile(sidecar, mutate(good), sampledFilePerm); err != nil {
			t.Fatal(err)
		}
		assertSameReader(t, full, openForTest(t, dir, true, 32))
		rewritten, _ := os.ReadFile(sidecar)
		if !reflect.DeepEqual(rewritten, good) {
			t.Fatalf("%s: sidecar was not rewritten", name)
		}
	}

	assertSameReader(t, openForTest(t, dir, false, 64), openForTest(t, dir, true, 64))
}
