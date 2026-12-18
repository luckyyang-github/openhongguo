package media

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"time"
)

// CheckExistingEpisode verifies an episode file that an earlier run, an
// older ohg or another program left on disk: its top-level MP4 boxes must
// fill the file exactly and include a moov and an mdat, and its video must
// pass CheckEpisode. The box walk is what catches a truncated copy of a
// fast-start file, whose moov still promises the full duration.
func (l *Launcher) CheckExistingEpisode(ctx context.Context, path string, expected time.Duration) error {
	if err := checkMP4Boxes(path); err != nil {
		return err
	}
	return l.CheckEpisode(ctx, path, expected)
}

// checkMP4Boxes walks the top-level boxes of an MP4 file (ISO/IEC 14496-12
// §4.2): a 32-bit big-endian size and a 4-byte type, where size 1 means a
// 64-bit size follows and size 0 means the box runs to the end of the file.
// Every box must end inside the file and the last one exactly at its end,
// so a file cut short anywhere, in the mdat or before a trailing moov, fails.
// It reads only the box headers.
func checkMP4Boxes(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	var hdr [16]byte
	var moov, mdat bool
	for pos := int64(0); pos < size; {
		left := size - pos
		if left < 8 {
			return fmt.Errorf("truncated MP4: %d stray bytes at offset %d", left, pos)
		}
		if _, err := f.ReadAt(hdr[:8], pos); err != nil {
			return err
		}
		n := int64(binary.BigEndian.Uint32(hdr[:4]))
		typ := fmt.Sprintf("%q", hdr[4:8])
		head := int64(8)
		switch n {
		case 0:
			n = left
		case 1:
			if left < 16 {
				return fmt.Errorf("truncated MP4: %s box header at offset %d", typ, pos)
			}
			if _, err := f.ReadAt(hdr[8:16], pos+8); err != nil {
				return err
			}
			large := binary.BigEndian.Uint64(hdr[8:16])
			if large > math.MaxInt64 {
				return fmt.Errorf("invalid MP4: %s box size %d at offset %d", typ, large, pos)
			}
			n, head = int64(large), 16
		}
		if n < head {
			return fmt.Errorf("invalid MP4: %s box size %d at offset %d", typ, n, pos)
		}
		if n > left {
			return fmt.Errorf("truncated MP4: %s box at offset %d needs %d bytes, file has %d", typ, pos, n, left)
		}
		switch string(hdr[4:8]) {
		case "moov":
			moov = true
		case "mdat":
			mdat = true
		}
		pos += n
	}
	if !moov {
		return errors.New("invalid MP4: no moov box")
	}
	if !mdat {
		return errors.New("invalid MP4: no mdat box")
	}
	return nil
}
