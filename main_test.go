package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestVerifyBmapReadbackChecksCompleteBootRanges(t *testing.T) {
	const bs = int64(4096)
	device := make([]byte, 4*bs)
	for i := range device {
		device[i] = byte(i % 251)
	}
	bmap := bmapXML{
		ChecksumType: " sha256 ",
		BlockMap: bmapBlockMap{Ranges: []bmapRange{
			{Value: "0-1", Chksum: checksum(device[0 : 2*bs])},
			{Value: "3", Chksum: checksum(device[3*bs : 4*bs])},
		}},
	}

	verified, mismatches, err := verifyBmapReadback(
		bytes.NewReader(device), bmap, bs, int64(len(device)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(3 * bs); verified != want {
		t.Fatalf("verified %d bytes, want %d", verified, want)
	}
	if len(mismatches) != 0 {
		t.Fatalf("unexpected mismatches: %v", mismatches)
	}
}

func TestVerifyBmapReadbackReportsDeviceMismatch(t *testing.T) {
	const bs = int64(4096)
	device := bytes.Repeat([]byte{0x5a}, int(bs))
	bmap := bmapXML{
		ChecksumType: "sha256",
		BlockMap: bmapBlockMap{Ranges: []bmapRange{
			{Value: "0", Chksum: checksum(bytes.Repeat([]byte{0xa5}, int(bs)))},
		}},
	}

	_, mismatches, err := verifyBmapReadback(
		bytes.NewReader(device), bmap, bs, bs,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(mismatches) != 1 || mismatches[0] != "0" {
		t.Fatalf("mismatches = %v, want [0]", mismatches)
	}
	if got := formatRangeFailures(mismatches, 5); got != " (device ranges: 0)" {
		t.Fatalf("formatted mismatch = %q", got)
	}
}

func TestVerifyBmapReadbackChecksSmallBoundaryCrossingRange(t *testing.T) {
	const bs = int64(4096)
	device := bytes.Repeat([]byte{0x33}, int(4*bs))
	bmap := bmapXML{
		ChecksumType: "sha256",
		BlockMap: bmapBlockMap{Ranges: []bmapRange{
			{Value: "0", Chksum: checksum(device[:bs])},
			{Value: "1-3", Chksum: checksum(device[bs:])},
		}},
	}

	verified, mismatches, err := verifyBmapReadback(
		bytes.NewReader(device), bmap, bs, 2*bs,
	)
	if err != nil {
		t.Fatal(err)
	}
	if verified != 4*bs {
		t.Fatalf("verified %d bytes, want %d", verified, 4*bs)
	}
	if len(mismatches) != 0 {
		t.Fatalf("unexpected mismatches: %v", mismatches)
	}
}

func writeGzip(t *testing.T, path string, data []byte) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func randomData(n int) []byte {
	data := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(data)
	return data
}

func copyImageFile(t *testing.T, path string) ([]byte, error) {
	t.Helper()
	src, err := openImage(path)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var dst bytes.Buffer
	_, err = copyImage(&dst, src, make([]byte, 64*1024), -1)
	return dst.Bytes(), err
}

func TestCopyImageAcceptsCompleteGzip(t *testing.T) {
	data := randomData(1<<20 + 1234)
	path := filepath.Join(t.TempDir(), "image.sdimg.gz")
	writeGzip(t, path, data)

	got, err := copyImageFile(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("copied %d bytes, want %d identical bytes", len(got), len(data))
	}
}

func TestCopyImageRejectsTruncatedGzip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "image.sdimg.gz")
	writeGzip(t, path, randomData(1<<20))
	gz, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, cut := range []int{len(gz) / 2, len(gz) - 4} {
		if err := os.WriteFile(path, gz[:cut], 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := copyImageFile(t, path); err == nil {
			t.Fatalf("truncated to %d of %d bytes: copy succeeded", cut, len(gz))
		}
	}
}

func TestCopyImageAcceptsShortFinalRawBlock(t *testing.T) {
	data := randomData(3*64*1024 + 512)
	path := filepath.Join(t.TempDir(), "image.sdimg")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := copyImageFile(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("copied %d bytes, want %d identical bytes", len(got), len(data))
	}
}

func newFakeDevice(t *testing.T, size int64, fill byte) *os.File {
	t.Helper()
	dev, err := os.Create(filepath.Join(t.TempDir(), "device"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dev.Close() })
	if _, err := dev.Write(bytes.Repeat([]byte{fill}, int(size))); err != nil {
		t.Fatal(err)
	}
	return dev
}

func readDevice(t *testing.T, dev *os.File, off, n int64) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := dev.ReadAt(buf, off); err != nil {
		t.Fatal(err)
	}
	return buf
}

func TestWriteTwoPhaseRejectsTruncatedGzipBeforeBootArea(t *testing.T) {
	const bootBytes = blockSize
	data := randomData(3 * blockSize)
	path := filepath.Join(t.TempDir(), "image.sdimg.gz")
	writeGzip(t, path, data)
	gz, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, gz[:len(gz)*3/4], 0o644); err != nil {
		t.Fatal(err)
	}
	dev := newFakeDevice(t, bootBytes, 0xee)

	if err := writeTwoPhase(path, dev, bootBytes); err == nil {
		t.Fatal("two-phase write of truncated gzip succeeded")
	}
	if !bytes.Equal(readDevice(t, dev, 0, bootBytes), bytes.Repeat([]byte{0xee}, bootBytes)) {
		t.Fatal("boot area was written")
	}
}

func TestWriteTwoPhaseWritesCompleteGzip(t *testing.T) {
	const bootBytes = blockSize
	data := randomData(3*blockSize + 4096)
	path := filepath.Join(t.TempDir(), "image.sdimg.gz")
	writeGzip(t, path, data)
	dev := newFakeDevice(t, 0, 0)

	if err := writeTwoPhase(path, dev, bootBytes); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readDevice(t, dev, 0, int64(len(data))), data) {
		t.Fatal("device contents differ from image")
	}
}

func TestWriteBmapPhasesSkipsBootAreaAfterSourceChecksumError(t *testing.T) {
	const bs = int64(4096)
	bootBlock := bytes.Repeat([]byte{0x11}, int(bs))
	path := filepath.Join(t.TempDir(), "image.sdimg")
	img, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := img.Write(bootBlock); err != nil {
		t.Fatal(err)
	}
	firstRootBlock := bootAreaBytes / bs
	if err := img.Truncate(bootAreaBytes + bs); err != nil {
		t.Fatal(err)
	}
	img.Close()

	bmap := bmapXML{
		ChecksumType: "sha256",
		BlocksCount:  firstRootBlock + 1,
		BlockMap: bmapBlockMap{Ranges: []bmapRange{
			{Value: "0", Chksum: checksum(bootBlock)},
			{Value: strconv.FormatInt(firstRootBlock, 10), Chksum: checksum([]byte("not this block"))},
		}},
	}
	dev := newFakeDevice(t, bs, 0xee)

	if _, writtenB, err := writeBmapPhases(path, dev, bmap, bs); err == nil {
		t.Fatal("bmap write with source checksum error succeeded")
	} else if writtenB != 0 {
		t.Fatalf("phase B wrote %d bytes", writtenB)
	}
	if !bytes.Equal(readDevice(t, dev, 0, bs), bytes.Repeat([]byte{0xee}, int(bs))) {
		t.Fatal("boot area was written")
	}
}

func TestWriteBmapPhasesRejectsTruncatedImageWithoutChecksums(t *testing.T) {
	const bs = int64(4096)
	firstRootBlock := bootAreaBytes / bs
	data := make([]byte, bootAreaBytes+2*bs)
	copy(data, bytes.Repeat([]byte{0x11}, int(bs)))
	copy(data[bootAreaBytes:], randomData(int(2*bs)))
	bmap := bmapXML{
		BlocksCount: firstRootBlock + 2,
		BlockMap: bmapBlockMap{Ranges: []bmapRange{
			{Value: "0"},
			{Value: fmt.Sprintf("%d-%d", firstRootBlock, firstRootBlock+1)},
		}},
	}

	gzPath := filepath.Join(t.TempDir(), "image.sdimg.gz")
	writeGzip(t, gzPath, data)
	gz, err := os.ReadFile(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gzPath, gz[:len(gz)-100], 0o644); err != nil {
		t.Fatal(err)
	}
	rawPath := filepath.Join(t.TempDir(), "image.sdimg")
	if err := os.WriteFile(rawPath, data[:bootAreaBytes+bs], 0o644); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{gzPath, rawPath} {
		dev := newFakeDevice(t, bs, 0xee)
		if _, writtenB, err := writeBmapPhases(path, dev, bmap, bs); err == nil {
			t.Fatalf("%s: bmap write of truncated image succeeded", filepath.Base(path))
		} else if writtenB != 0 {
			t.Fatalf("%s: phase B wrote %d bytes", filepath.Base(path), writtenB)
		}
		if !bytes.Equal(readDevice(t, dev, 0, bs), bytes.Repeat([]byte{0xee}, int(bs))) {
			t.Fatalf("%s: boot area was written", filepath.Base(path))
		}
	}
}
