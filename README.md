# librescoot-flasher

Fast firmware flasher with bmap support for Librescoot scooters.

Part of the [Librescoot](https://librescoot.org/) open-source platform.

## Features

- Sparse writes via bmap (only mapped blocks written)
- Two-phase safe flash (partitions first, boot area last)
- Gzip decompression on-the-fly, with truncated or corrupt streams rejected
- SHA256 verification of bmap source ranges
- Direct-I/O readback verification of boot-critical mapped ranges
- Machine-readable write and verification progress on stderr

## Usage

**Bmap mode** (fastest, writes only mapped blocks):
```
librescoot-flasher --image firmware.sdimg.gz --bmap firmware.bmap --device /dev/sdb
```

**Two-phase mode** (safe: partitions written before boot sector):
```
librescoot-flasher --image firmware.sdimg.gz --device /dev/sdb --two-phase
```

**Sequential mode** (full image write, no bmap):
```
librescoot-flasher --image firmware.sdimg --device /dev/sdb
```

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--image` | required | Firmware image (`.sdimg` or `.sdimg.gz`) |
| `--device` | required | Target block device |
| `--bmap` | — | Bmap file path (enables sparse writes) |
| `--two-phase` | false | Write partitions first, boot area last |
| `--boot-blocks` | 6 | Boot area size in 4 MB blocks (two-phase only) |
| `--version` | — | Print version and exit |

## Progress output

Progress is reported on stderr:

```
TOTAL:<bytes>             # emitted once at start
PROGRESS:<bytes>          # bytes written, at most once per second
VERIFY_PROGRESS:<bytes>   # device bytes read back, at most once per second
DONE                      # emitted on success
ERROR: <message>          # emitted on failure
```

Two-phase bmap mode emits `PHASE:write`, `PHASE:A`, `PHASE:B`, and
`PHASE:verify`. A successful bmap flash has both durable writes and verified
readback of every mapped range that starts within the first 24 MiB (including
reasonably sized ranges that cross that boundary). If any source range fails
its bmap checksum in phase A, the flasher exits with an error before phase B,
leaving the existing boot area in place.

Sequential and `--two-phase` modes read a gzip image through its CRC and size
trailer, so a truncated or corrupt `.sdimg.gz` fails instead of being reported
as a successful partial write. In `--two-phase` mode this is detected in phase
A, before the boot area is written. Bmap mode fails in phase A if the image
ends before every mapped range has been read, regardless of checksum type.

## Build

```
go build .
```

Or use the Makefile:

```
make          # all platforms
make linux    # linux/amd64 + linux/arm64
make arm      # linux/arm (armv7)
make darwin   # darwin/arm64
make windows  # windows/amd64
make clean
```

## License

Original Librescoot code in this repository is available, at your option, under
[AGPL-3.0-only](LICENSE) or [CC-BY-NC-SA-4.0](LICENSE.CC-BY-NC-SA-4.0).
Third-party code retains its existing license.

The maintainers reserve the right to grant separate licenses for commercial distribution; please contact the maintainers to discuss commercial licensing.

[![AGPL v3][agpl-image]][agpl-3.0]

[agpl-3.0]: https://www.gnu.org/licenses/agpl-3.0.en.html
[agpl-image]: https://www.gnu.org/graphics/agplv3-88x31.png
