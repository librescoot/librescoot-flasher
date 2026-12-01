package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"flag"
	"fmt"
	"hash"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

var version = "dev"

func main() {
	imagePath := flag.String("image", "", "Path to firmware image (.sdimg.gz or .sdimg)")
	bmapPath := flag.String("bmap", "", "Path to bmap file (optional, enables sparse writes)")
	devicePath := flag.String("device", "", "Target block device (e.g. /dev/sdb)")
	twoPhase := flag.Bool("two-phase", false, "Write partitions first, boot area last (safe flash)")
	bootBlocks := flag.Int("boot-blocks", 6, "Number of 4MB blocks in the boot area (for --two-phase)")
	showVersion := flag.Bool("version", false, "Show version")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		os.Exit(0)
	}

	if *imagePath == "" || *devicePath == "" {
		fmt.Fprintf(os.Stderr, "Usage: librescoot-flasher --image IMAGE --device DEVICE [--bmap BMAP] [--two-phase]\n")
		os.Exit(1)
	}

	// On Windows, ensure disk is brought back online on exit
	defer cleanupPlatform()

	var err error
	if *bmapPath != "" {
		err = flashWithBmap(*imagePath, *bmapPath, *devicePath)
	} else if *twoPhase {
		err = flashTwoPhase(*imagePath, *devicePath, *bootBlocks)
	} else {
		err = flashSequential(*imagePath, *devicePath)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "DONE\n")
}

// progress reports bytes written to stderr, throttled to at most once per second.
var lastProgressTime time.Time
var lastVerifyProgressTime time.Time

func progress(written int64) {
	now := time.Now()
	if now.Sub(lastProgressTime) >= time.Second {
		fmt.Fprintf(os.Stderr, "PROGRESS:%d\n", written)
		lastProgressTime = now
	}
}

func progressFinal(written int64) {
	fmt.Fprintf(os.Stderr, "PROGRESS:%d\n", written)
}

func verifyProgress(read int64) {
	now := time.Now()
	if now.Sub(lastVerifyProgressTime) >= time.Second {
		fmt.Fprintf(os.Stderr, "VERIFY_PROGRESS:%d\n", read)
		lastVerifyProgressTime = now
	}
}

func verifyProgressFinal(read int64) {
	fmt.Fprintf(os.Stderr, "VERIFY_PROGRESS:%d\n", read)
}

// openImage opens a firmware image, decompressing gzip if needed.
func openImage(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("gzip: %w", err)
		}
		return &gzipReadCloser{gz: gz, file: f}, nil
	}
	return f, nil
}

type gzipReadCloser struct {
	gz   *gzip.Reader
	file *os.File
}

func (g *gzipReadCloser) Read(p []byte) (int, error) { return g.gz.Read(p) }
func (g *gzipReadCloser) Close() error {
	g.gz.Close()
	return g.file.Close()
}

// openDevice opens a block device for writing.
func openDevice(path string) (*os.File, error) {
	return openDevicePlatform(path)
}

const blockSize = 4 * 1024 * 1024 // 4MB

// flashSequential writes the full image sequentially (no bmap).
func flashSequential(imagePath, devicePath string) error {
	fmt.Fprintf(os.Stderr, "Sequential flash: %s -> %s\n", imagePath, devicePath)

	// Report total size
	if fi, err := os.Stat(imagePath); err == nil {
		fmt.Fprintf(os.Stderr, "TOTAL:%d\n", fi.Size())
	}

	src, err := openImage(imagePath)
	if err != nil {
		return fmt.Errorf("opening image: %w", err)
	}
	defer src.Close()

	dev, err := openDevice(devicePath)
	if err != nil {
		return fmt.Errorf("opening device: %w", err)
	}
	defer dev.Close()

	buf, releaseBuf, err := allocDeviceBuffer(blockSize)
	if err != nil {
		return fmt.Errorf("allocating device buffer: %w", err)
	}
	defer releaseBuf()
	totalWritten, err := copyImage(dev, src, buf, -1)
	if err != nil {
		return err
	}

	if err := syncDevicePlatform(dev); err != nil {
		return fmt.Errorf("sync after write: %w", err)
	}
	if err := finishDevicePlatform(dev); err != nil {
		return fmt.Errorf("protecting device after write: %w", err)
	}
	progressFinal(totalWritten)
	fmt.Fprintf(os.Stderr, "Written %d bytes\n", totalWritten)
	return nil
}

// readBlock fills buf like io.ReadFull but reports only io.EOF from src as a
// clean end of input. gzip returns io.EOF after verifying its CRC and size
// trailer and io.ErrUnexpectedEOF for a truncated stream, which stays an error.
func readBlock(src io.Reader, buf []byte) (n int, eof bool, err error) {
	for n < len(buf) {
		m, err := src.Read(buf[n:])
		n += m
		if err == io.EOF {
			return n, true, nil
		}
		if err != nil {
			return n, false, err
		}
	}
	return n, false, nil
}

// copyImage copies src to dst in len(buf) blocks until src ends cleanly or,
// with limit >= 0, at least limit bytes have been written.
func copyImage(dst io.Writer, src io.Reader, buf []byte, limit int64) (int64, error) {
	var written int64
	for limit < 0 || written < limit {
		n, eof, err := readBlock(src, buf)
		if err != nil {
			return written, fmt.Errorf("read after %d bytes: %w", written, err)
		}
		if n > 0 {
			if _, err := dst.Write(buf[:n]); err != nil {
				return written, fmt.Errorf("write after %d bytes: %w", written, err)
			}
			written += int64(n)
			progress(written)
		}
		if eof {
			break
		}
	}
	return written, nil
}

// flashTwoPhase writes partitions first (skip boot area), then boot area last.
func flashTwoPhase(imagePath, devicePath string, bootBlocks int) error {
	bootBytes := int64(bootBlocks) * blockSize
	fmt.Fprintf(os.Stderr, "Two-phase flash: boot area = %d blocks (%d bytes)\n", bootBlocks, bootBytes)

	dev, err := openDevice(devicePath)
	if err != nil {
		return fmt.Errorf("opening device: %w", err)
	}
	defer dev.Close()

	if err := writeTwoPhase(imagePath, dev, bootBytes); err != nil {
		return err
	}
	if err := finishDevicePlatform(dev); err != nil {
		return fmt.Errorf("protecting device after write: %w", err)
	}
	return nil
}

// writeTwoPhase writes the whole image past bootBytes, syncs, and only then
// writes the boot area. Phase A reads the source to its end, so a truncated or
// corrupt gzip stream fails before the boot area is touched.
func writeTwoPhase(imagePath string, dev *os.File, bootBytes int64) error {
	buf, releaseBuf, err := allocDeviceBuffer(blockSize)
	if err != nil {
		return fmt.Errorf("allocating device buffer: %w", err)
	}
	defer releaseBuf()

	fmt.Fprintf(os.Stderr, "PHASE:A\n")
	src, err := openImage(imagePath)
	if err != nil {
		return err
	}
	defer src.Close()
	if _, err := io.CopyN(io.Discard, src, bootBytes); err != nil {
		return fmt.Errorf("skipping boot area in source: %w", err)
	}
	if _, err := dev.Seek(bootBytes, io.SeekStart); err != nil {
		return fmt.Errorf("seeking device: %w", err)
	}
	written, err := copyImage(dev, src, buf, -1)
	if err != nil {
		return fmt.Errorf("phase A: %w", err)
	}
	if err := syncDevicePlatform(dev); err != nil {
		return fmt.Errorf("sync after phase A: %w", err)
	}
	progressFinal(written)
	fmt.Fprintf(os.Stderr, "Phase A: %d bytes written\n", written)

	fmt.Fprintf(os.Stderr, "PHASE:B\n")
	srcB, err := openImage(imagePath)
	if err != nil {
		return err
	}
	defer srcB.Close()
	if _, err := dev.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seeking device to start: %w", err)
	}
	written, err = copyImage(dev, srcB, buf, bootBytes)
	if err != nil {
		return fmt.Errorf("phase B: %w", err)
	}
	if err := syncDevicePlatform(dev); err != nil {
		return fmt.Errorf("sync after phase B: %w", err)
	}
	progressFinal(written)
	fmt.Fprintf(os.Stderr, "Phase B: %d bytes written (boot area)\n", written)
	return nil
}

// Bmap XML structures
type bmapXML struct {
	XMLName           xml.Name     `xml:"bmap"`
	Version           string       `xml:"version,attr"`
	ImageSize         int64        `xml:"ImageSize"`
	BlockSize         int64        `xml:"BlockSize"`
	BlocksCount       int64        `xml:"BlocksCount"`
	MappedBlocksCount int64        `xml:"MappedBlocksCount"`
	ChecksumType      string       `xml:"ChecksumType"`
	BlockMap          bmapBlockMap `xml:"BlockMap"`
}

type bmapBlockMap struct {
	Ranges []bmapRange `xml:"Range"`
}

type bmapRange struct {
	Chksum string `xml:"chksum,attr"`
	Value  string `xml:",chardata"`
}

func (r bmapRange) parse() (start, end int64, err error) {
	parts := strings.SplitN(strings.TrimSpace(r.Value), "-", 2)
	start, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	if len(parts) == 2 {
		end, err = strconv.ParseInt(parts[1], 10, 64)
	} else {
		end = start
	}
	return
}

// bootAreaBytes is the size of the U-Boot env / bootloader region kept
// intact during phase A so a mid-flash failure leaves the device able to
// re-enter UMS mode on next boot. Matches BOOT_AREA_BLOCKS=6 (* 4 MB)
// used by the trampoline and the installer's two-phase fallback.
const bootAreaBytes int64 = 24 * 1024 * 1024

// flashWithBmap writes only mapped blocks from the bmap, in two passes:
//
//	Phase A: write everything outside the first 24 MB. Per-range SHA-256
//	         checksums (bmap-published) are verified during this pass —
//	         we read each range fully even when only part of it gets
//	         written, so the hash covers the same bytes the bmap signed.
//	Sync.
//	Phase B: re-open the source and write the deferred boot-area bytes.
//
// If anything fails before Phase B completes the U-Boot env is still the
// pre-flash one, so the device boots back into UMS and the user can
// retry without re-running the prep step.
func flashWithBmap(imagePath, bmapPath, devicePath string) error {
	bmapData, err := os.ReadFile(bmapPath)
	if err != nil {
		return fmt.Errorf("reading bmap: %w", err)
	}
	var bmap bmapXML
	if err := xml.Unmarshal(bmapData, &bmap); err != nil {
		return fmt.Errorf("parsing bmap: %w", err)
	}
	if bmap.BlocksCount <= 0 {
		return fmt.Errorf("invalid bmap: BlocksCount %d", bmap.BlocksCount)
	}

	mappedBytes := bmap.MappedBlocksCount * bmap.BlockSize
	fmt.Fprintf(os.Stderr, "TOTAL:%d\n", mappedBytes)
	fmt.Fprintf(os.Stderr, "Bmap: %d/%d blocks mapped (%d%% of %d bytes), block size %d\n",
		bmap.MappedBlocksCount, bmap.BlocksCount,
		bmap.MappedBlocksCount*100/bmap.BlocksCount,
		bmap.ImageSize, bmap.BlockSize)

	bs := bmap.BlockSize
	if bs == 0 {
		bs = 4096
	}

	dev, err := openDevice(devicePath)
	if err != nil {
		return fmt.Errorf("opening device: %w", err)
	}
	defer dev.Close()

	fmt.Fprintf(os.Stderr, "PHASE:write\n")
	writtenA, writtenB, err := writeBmapPhases(imagePath, dev, bmap, bs)
	if err != nil {
		return err
	}

	// Read the boot-critical mapped ranges back through the same direct-I/O
	// descriptor while the exclusive device claim is still held. This avoids
	// both the host page cache and an automounter race between write and verify.
	fmt.Fprintf(os.Stderr, "PHASE:verify\n")
	verifiedBytes, deviceMismatches, err := verifyBmapReadback(
		dev, bmap, bs, bootAreaBytes,
	)
	if err != nil {
		// Writes and flushes completed; preserve the same post-flash host-side
		// protection even when verification itself cannot finish.
		_ = finishDevicePlatform(dev)
		return fmt.Errorf("device readback: %w", err)
	}
	verifyProgressFinal(verifiedBytes)

	if err := finishDevicePlatform(dev); err != nil {
		return fmt.Errorf("protecting device after write: %w", err)
	}

	totalWritten := writtenA + writtenB
	progressFinal(totalWritten)
	fmt.Fprintf(os.Stderr, "Phase B: %d bytes written (boot area)\n", writtenB)
	fmt.Fprintf(os.Stderr, "Written %d bytes (%d mapped blocks)\n", totalWritten, bmap.MappedBlocksCount)

	if len(deviceMismatches) > 0 {
		return fmt.Errorf(
			"checksum errors: device=%d%s",
			len(deviceMismatches),
			formatRangeFailures(deviceMismatches, 5),
		)
	}
	return nil
}

// writeBmapPhases runs Phase A, syncs, and runs Phase B only if every source
// range matched its bmap checksum, so a corrupt image or mismatched bmap never
// gets a fresh boot area on top of it.
func writeBmapPhases(imagePath string, dev *os.File, bmap bmapXML, bs int64) (int64, int64, error) {
	fmt.Fprintf(os.Stderr, "PHASE:A\n")
	srcA, err := openImage(imagePath)
	if err != nil {
		return 0, 0, fmt.Errorf("opening image (phase A): %w", err)
	}
	writtenA, sourceChecksumErrors, err := bmapPass(srcA, dev, bmap, bs, bootAreaBytes, false, 0)
	srcA.Close()
	if err != nil {
		return writtenA, 0, err
	}
	if err := syncDevicePlatform(dev); err != nil {
		return writtenA, 0, fmt.Errorf("sync after phase A: %w", err)
	}
	fmt.Fprintf(os.Stderr, "Phase A: %d bytes written\n", writtenA)
	if sourceChecksumErrors > 0 {
		return writtenA, 0, fmt.Errorf("source checksum errors in %d ranges, boot area not written", sourceChecksumErrors)
	}

	fmt.Fprintf(os.Stderr, "PHASE:B\n")
	srcB, err := openImage(imagePath)
	if err != nil {
		return writtenA, 0, fmt.Errorf("opening image (phase B): %w", err)
	}
	defer srcB.Close()
	writtenB, _, err := bmapPass(srcB, dev, bmap, bs, bootAreaBytes, true, writtenA)
	if err != nil {
		return writtenA, writtenB, err
	}
	if err := syncDevicePlatform(dev); err != nil {
		return writtenA, writtenB, fmt.Errorf("sync after phase B: %w", err)
	}
	return writtenA, writtenB, nil
}

// bmapPass walks the bmap ranges once. When bootPass is false (Phase A)
// it reads & hashes every range and writes only the bytes >= bootBytes,
// verifying per-range SHA-256 against the bmap. When bootPass is true
// (Phase B) it skips the source for ranges entirely outside the boot
// area and writes only the bytes < bootBytes.
//
// startProgress lets Phase B's progress counter pick up where Phase A
// left off so the host UI sees a monotonic total.
func bmapPass(src io.Reader, dev io.WriteSeeker, bmap bmapXML, bs int64, bootBytes int64, bootPass bool, startProgress int64) (int64, int, error) {
	const writeBufSize = 4 * 1024 * 1024
	buf, releaseBuf, err := allocDeviceBuffer(writeBufSize)
	if err != nil {
		return 0, 0, fmt.Errorf("allocating device buffer: %w", err)
	}
	defer releaseBuf()

	var srcPos int64
	var phaseWritten int64
	var checksumErrors int

	cumulative := startProgress

	for _, rng := range bmap.BlockMap.Ranges {
		start, end, err := rng.parse()
		if err != nil {
			return phaseWritten, checksumErrors, fmt.Errorf("parsing range %q: %w", rng.Value, err)
		}
		rangeStart := start * bs
		rangeEnd := (end + 1) * bs

		// Phase B can short-circuit ranges that don't touch the boot area.
		if bootPass && rangeStart >= bootBytes {
			if rangeEnd > srcPos {
				skip := rangeEnd - srcPos
				if _, err := io.CopyN(io.Discard, src, skip); err != nil {
					return phaseWritten, checksumErrors, fmt.Errorf("phase B skip to %d: %w", rangeEnd, err)
				}
				srcPos = rangeEnd
			}
			continue
		}

		// Discard unmapped source bytes before this range starts.
		if rangeStart > srcPos {
			skip := rangeStart - srcPos
			if _, err := io.CopyN(io.Discard, src, skip); err != nil {
				return phaseWritten, checksumErrors, fmt.Errorf("skip to offset %d: %w", rangeStart, err)
			}
			srcPos = rangeStart
		}

		// Compute the [writeStart, writeEnd) sub-range we want to commit
		// in this pass. Phase A: anything >= bootBytes. Phase B: anything
		// < bootBytes.
		var writeStart, writeEnd int64
		if bootPass {
			writeStart = rangeStart
			writeEnd = rangeEnd
			if writeEnd > bootBytes {
				writeEnd = bootBytes
			}
		} else {
			writeStart = rangeStart
			if writeStart < bootBytes {
				writeStart = bootBytes
			}
			writeEnd = rangeEnd
		}

		var h hash.Hash
		if !bootPass {
			h = sha256.New()
		}

		if writeStart < writeEnd {
			if _, err := dev.Seek(writeStart, io.SeekStart); err != nil {
				return phaseWritten, checksumErrors, fmt.Errorf("seek to %d: %w", writeStart, err)
			}
		}

		// Read the entire range from source so the hash covers exactly
		// what the bmap signed. Write only the chunk that overlaps
		// [writeStart, writeEnd).
		rangeRemaining := rangeEnd - rangeStart
		rangeOffset := rangeStart
		for rangeRemaining > 0 {
			readSize := int64(len(buf))
			if readSize > rangeRemaining {
				readSize = rangeRemaining
			}
			n, eof, readErr := readBlock(src, buf[:readSize])
			if readErr != nil {
				return phaseWritten, checksumErrors, fmt.Errorf("read at offset %d: %w", rangeOffset, readErr)
			}
			if eof && int64(n) < readSize {
				return phaseWritten, checksumErrors, fmt.Errorf("image ends at offset %d inside range %s", rangeOffset+int64(n), strings.TrimSpace(rng.Value))
			}
			if h != nil {
				h.Write(buf[:n])
			}
			if writeStart < writeEnd {
				chunkStart := rangeOffset
				chunkEnd := chunkStart + int64(n)
				inS := writeStart
				if chunkStart > inS {
					inS = chunkStart
				}
				inE := writeEnd
				if chunkEnd < inE {
					inE = chunkEnd
				}
				if inS < inE {
					off := inS - chunkStart
					length := inE - inS
					if _, err := dev.Write(buf[off : off+length]); err != nil {
						return phaseWritten, checksumErrors, fmt.Errorf("write at offset %d: %w", inS, err)
					}
					phaseWritten += length
					cumulative += length
					progress(cumulative)
				}
			}
			srcPos += int64(n)
			rangeOffset += int64(n)
			rangeRemaining -= int64(n)
		}

		// Per-range checksum is only meaningful in Phase A where we
		// hashed the full source bytes for the range.
		if !bootPass && rng.Chksum != "" && strings.TrimSpace(bmap.ChecksumType) == "sha256" {
			got := hex.EncodeToString(h.Sum(nil))
			if got != rng.Chksum {
				fmt.Fprintf(os.Stderr, "CHECKSUM MISMATCH range %d-%d: expected %s, got %s\n",
					start, end, rng.Chksum, got)
				checksumErrors++
			}
		}
	}

	return phaseWritten, checksumErrors, nil
}

// verifyBmapReadback hashes complete mapped ranges in the boot-critical
// window directly from the target. Bmap provides only whole-range checksums,
// so a reasonably sized range crossing the boundary is verified in full.
// Larger crossing ranges are skipped to keep readback time bounded.
func verifyBmapReadback(dev io.ReadSeeker, bmap bmapXML, bs, limit int64) (int64, []string, error) {
	if strings.TrimSpace(bmap.ChecksumType) != "sha256" {
		return 0, nil, fmt.Errorf("unsupported bmap checksum type %q", bmap.ChecksumType)
	}

	const readBufSize = 4 * 1024 * 1024
	buf, releaseBuf, err := allocDeviceBuffer(readBufSize)
	if err != nil {
		return 0, nil, fmt.Errorf("allocating readback buffer: %w", err)
	}
	defer releaseBuf()

	var verified int64
	var mismatches []string
	for _, rng := range bmap.BlockMap.Ranges {
		start, end, err := rng.parse()
		if err != nil {
			return verified, mismatches, fmt.Errorf("parsing range %q: %w", rng.Value, err)
		}
		rangeStart := start * bs
		rangeEnd := (end + 1) * bs
		if rangeStart >= limit {
			continue
		}
		if rangeEnd > limit {
			const maxBoundaryRangeBytes int64 = 32 * 1024 * 1024
			if rangeEnd-rangeStart > maxBoundaryRangeBytes {
				fmt.Fprintf(os.Stderr, "VERIFY_SKIP:%s crosses boot-critical boundary and is too large\n", strings.TrimSpace(rng.Value))
				continue
			}
		}
		if rng.Chksum == "" {
			return verified, mismatches, fmt.Errorf("range %s has no checksum", strings.TrimSpace(rng.Value))
		}
		if _, err := dev.Seek(rangeStart, io.SeekStart); err != nil {
			return verified, mismatches, fmt.Errorf("seeking to range %s: %w", strings.TrimSpace(rng.Value), err)
		}

		h := sha256.New()
		remaining := rangeEnd - rangeStart
		for remaining > 0 {
			readSize := int64(len(buf))
			if readSize > remaining {
				readSize = remaining
			}
			n, readErr := io.ReadFull(dev, buf[:readSize])
			if n > 0 {
				_, _ = h.Write(buf[:n])
				verified += int64(n)
				remaining -= int64(n)
				verifyProgress(verified)
			}
			if readErr != nil {
				return verified, mismatches, fmt.Errorf(
					"reading range %s at byte %d: %w",
					strings.TrimSpace(rng.Value), rangeEnd-remaining, readErr,
				)
			}
		}

		got := hex.EncodeToString(h.Sum(nil))
		if got != rng.Chksum {
			name := strings.TrimSpace(rng.Value)
			fmt.Fprintf(os.Stderr, "DEVICE CHECKSUM MISMATCH range %s: expected %s, got %s\n", name, rng.Chksum, got)
			mismatches = append(mismatches, name)
		}
	}
	return verified, mismatches, nil
}

func formatRangeFailures(ranges []string, max int) string {
	if len(ranges) == 0 {
		return ""
	}
	shown := ranges
	if len(shown) > max {
		shown = shown[:max]
	}
	out := " (device ranges: " + strings.Join(shown, ", ")
	if len(ranges) > len(shown) {
		out += fmt.Sprintf(", and %d more", len(ranges)-len(shown))
	}
	return out + ")"
}
