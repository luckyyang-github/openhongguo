#!/usr/bin/env python3
"""Read and raise the picture buffering limits an HEVC MP4 declares.

Usage:
  hevc-limits.py limits FILE              print the SPS limits of FILE's decoder configuration
  hevc-limits.py target FILE...           print the smallest limits every FILE can be raised to
  hevc-limits.py inband FILE              check FILE's in-band VPS/SPS/PPS against its configuration
  hevc-limits.py raise SRC DST LIMITS     write SRC with its VPS/SPS raised to LIMITS as DST

normalize-episodes.sh uses it when episodes from two masters need the
in-band (hev1) form but their SPSs declare different limits. A decoder that
meets a deeper reorder or picture buffer mid-stream (FFmpeg's, for one)
mistimes the frames around the switch, so every episode must declare the same
sps_max_dec_pic_buffering_minus1, sps_max_num_reorder_pics and
sps_max_latency_increase_plus1 for each temporal sub-layer.

Raising a declared limit keeps a bitstream conforming, since it already meets
the lower one, and leaves every decoded picture as it was: only how long the
decoder holds pictures before output grows. Only those fields of the VPS and
SPS change; every other bit is copied, so no picture is re-encoded.

Limits print as one "dpb,reorder,latency" triple per sub-layer, space
separated, e.g. "7,3,0 7,4,0". Exit status: 0 done, 1 error, 3 the files
cannot be brought to one set of limits this way (different sub-layer layouts,
a raised picture buffer beyond what the level allows, in-band parameter sets
other than the configuration's); the reason goes to stderr.

raise needs SRC to carry its VPS and SPS only in its configuration (strip
in-band ones with ffmpeg's filter_units=remove_types=32|33|34 once inband
reports them the same) and its media data before moov, as ffmpeg writes by
default, so the larger configuration moves no sample. It checks the result
with ffmpeg's trace_headers: every other parameter-set field must read the
same as in SRC.
"""
import logging
import os
import re
import struct
import subprocess
import sys

logger = logging.getLogger(__name__)

VPS, SPS, PPS = 32, 33, 34

# MaxLumaPs by general_level_idc (H.265 Table A.8).
MAX_LUMA_PS = {30: 36864, 60: 122880, 63: 245760, 90: 552960, 93: 983040, 120: 2228224, 123: 2228224,
               150: 8912896, 153: 8912896, 156: 8912896, 180: 35651584, 183: 35651584, 186: 35651584}


class Declined(Exception):
    """The files cannot share one set of limits without re-encoding."""


# --- MP4 -------------------------------------------------------------------

def boxes(d, off, end):
    while off < end:
        size, typ = struct.unpack('>I4s', d[off:off + 8])
        hdr = 8
        if size == 1:
            size = struct.unpack('>Q', d[off + 8:off + 16])[0]
            hdr = 16
        elif size == 0:
            size = end - off
        if size < hdr or off + size > end:
            raise ValueError(f'malformed {typ!r} box at byte {off}')
        yield typ.decode('latin1'), (off, hdr, size)
        off += size


def child(d, box, name, skip=0):
    off, hdr, size = box
    for typ, found in boxes(d, off + hdr + skip, off + size):
        if typ == name:
            return found
    return None


def tracks(d):
    """(moov box, [(trak box, stbl box, path to hvcC or None)])."""
    moovs = [b for t, b in boxes(d, 0, len(d)) if t == 'moov']
    if len(moovs) != 1:
        raise ValueError('not an MP4 with one moov')
    moov = moovs[0]
    out = []
    for typ, trak in boxes(d, moov[0] + moov[1], moov[0] + moov[2]):
        if typ != 'trak':
            continue
        mdia = child(d, trak, 'mdia')
        minf = mdia and child(d, mdia, 'minf')
        stbl = minf and child(d, minf, 'stbl')
        if stbl is None:
            continue
        path = None
        stsd = child(d, stbl, 'stsd')
        # stsd has a version, flags and entry count before its entries; a
        # visual sample entry has 78 bytes of fields before its boxes.
        entry = stsd and (child(d, stsd, 'hvc1', skip=8) or child(d, stsd, 'hev1', skip=8))
        hvcc = entry and child(d, entry, 'hvcC', skip=78)
        if hvcc:
            path = [moov, trak, mdia, minf, stbl, stsd, entry, hvcc]
        out.append((trak, stbl, path))
    return moov, out


def hevc_track(d):
    moov, found = tracks(d)
    hevc = [(stbl, path) for _, stbl, path in found if path]
    if len(hevc) != 1:
        raise ValueError('not an MP4 with one HEVC track')
    return moov, found, hevc[0][0], hevc[0][1]


def full_box(d, stbl, name):
    box = child(d, stbl, name)
    return None if box is None else d[box[0] + box[1] + 4:box[0] + box[2]]


def chunk_offsets(d, stbl):
    co = full_box(d, stbl, 'stco')
    if co is not None:
        n = struct.unpack('>I', co[:4])[0]
        return struct.unpack(f'>{n}I', co[4:4 + 4 * n])
    co = full_box(d, stbl, 'co64')
    if co is None:
        return ()
    n = struct.unpack('>I', co[:4])[0]
    return struct.unpack(f'>{n}Q', co[4:4 + 8 * n])


def samples(d, stbl):
    """(offset, size) of every sample, from the chunk offsets, stsc and stsz."""
    offsets = chunk_offsets(d, stbl)
    sz = full_box(d, stbl, 'stsz')
    fixed, count = struct.unpack('>II', sz[:8])
    sizes = struct.unpack(f'>{count}I', sz[8:8 + 4 * count]) if fixed == 0 else [fixed] * count
    sc = full_box(d, stbl, 'stsc')
    runs = [struct.unpack('>III', sc[4 + 12 * i:16 + 12 * i]) for i in range(struct.unpack('>I', sc[:4])[0])]
    out, k = [], 0
    for chunk, start in enumerate(offsets, 1):
        per_chunk = [r[1] for r in runs if r[0] <= chunk][-1]
        for _ in range(per_chunk):
            out.append((start, sizes[k]))
            start += sizes[k]
            k += 1
    return out


def parse_hvcc(b):
    """hvcC payload -> (22 fixed bytes, [(array header byte, [NAL units])])."""
    arrays, q = [], 23
    for _ in range(b[22]):
        kind, count = b[q], struct.unpack('>H', b[q + 1:q + 3])[0]
        q += 3
        units = []
        for _ in range(count):
            n = struct.unpack('>H', b[q:q + 2])[0]
            units.append(b[q + 2:q + 2 + n])
            q += 2 + n
        arrays.append((kind, units))
    if q != len(b):
        raise ValueError('trailing bytes in hvcC')
    return b[:22], arrays


def build_hvcc(head, arrays):
    out = bytearray(head) + bytes([len(arrays)])
    for kind, units in arrays:
        out += bytes([kind]) + struct.pack('>H', len(units))
        for u in units:
            out += struct.pack('>H', len(u)) + u
    return bytes(out)


def configuration(d):
    """{NAL type: [units]} of the HEVC track's hvcC, and the NAL length size."""
    _, _, _, path = hevc_track(d)
    off, hdr, size = path[-1]
    head, arrays = parse_hvcc(d[off + hdr:off + size])
    units = {}
    for kind, nals in arrays:
        units.setdefault(kind & 0x3f, []).extend(nals)
    return units, (head[21] & 3) + 1


def inband(d):
    """The VPS/SPS/PPS units inside the HEVC track's samples."""
    _, _, stbl, path = hevc_track(d)
    off, hdr, size = path[-1]
    length_size = (d[off + hdr + 21] & 3) + 1
    found = []
    for start, n in samples(d, stbl):
        q = start
        while q < start + n:
            length = int.from_bytes(d[q:q + length_size], 'big')
            unit = d[q + length_size:q + length_size + length]
            if unit and (unit[0] >> 1) & 0x3f in (VPS, SPS, PPS):
                found.append(unit)
            q += length_size + length
    return found


# --- Parameter sets ----------------------------------------------------------

class Reader:
    def __init__(self, data):
        self.d, self.pos = data, 0

    def u(self, n):
        v = 0
        for _ in range(n):
            if self.pos >= 8 * len(self.d):
                raise ValueError('parameter set ends early')
            v = (v << 1) | ((self.d[self.pos >> 3] >> (7 - (self.pos & 7))) & 1)
            self.pos += 1
        return v

    def ue(self):
        zeros = 0
        while self.u(1) == 0:
            zeros += 1
            if zeros > 31:
                raise ValueError('bad Exp-Golomb code')
        return (1 << zeros) - 1 + self.u(zeros)


class Writer:
    def __init__(self):
        self.bits = []

    def u(self, n, v):
        self.bits += [(v >> (n - 1 - i)) & 1 for i in range(n)]

    def ue(self, v):
        x = v + 1
        self.u(x.bit_length() - 1, 0)
        self.u(x.bit_length(), x)

    def copy(self, data, start, end):
        r = Reader(data)
        r.pos = start
        self.bits += [r.u(1) for _ in range(end - start)]

    def rbsp(self):
        # rbsp_stop_one_bit, then zero bits to the byte boundary.
        bits = self.bits + [1]
        bits += [0] * (-len(bits) % 8)
        return bytes(int(''.join(map(str, bits[i:i + 8])), 2) for i in range(0, len(bits), 8))


def unescape(b):
    out, zeros = bytearray(), 0
    for x in b:
        if zeros >= 2 and x == 3:
            zeros = 0
            continue
        out.append(x)
        zeros = zeros + 1 if x == 0 else 0
    return bytes(out)


def escape(b):
    out, zeros = bytearray(), 0
    for x in b:
        if zeros >= 2 and x <= 3:
            out.append(3)
            zeros = 0
        out.append(x)
        zeros = zeros + 1 if x == 0 else 0
    return bytes(out)


def stop_bit(rbsp):
    """Bit position of rbsp_stop_one_bit: the last set bit."""
    i = len(rbsp) - 1
    while i >= 0 and rbsp[i] == 0:
        i -= 1
    if i < 0:
        raise ValueError('parameter set has no stop bit')
    k = 0
    while not (rbsp[i] >> k) & 1:
        k += 1
    return i * 8 + 7 - k


def profile_tier_level(r, max_sub_layers_minus1):
    """Skip profile_tier_level(1, n); return general_level_idc."""
    r.u(88)
    level = r.u(8)
    flags = [(r.u(1), r.u(1)) for _ in range(max_sub_layers_minus1)]
    if max_sub_layers_minus1 > 0:
        for _ in range(max_sub_layers_minus1, 8):
            r.u(2)
    for profile_present, level_present in flags:
        if profile_present:
            r.u(88)
        if level_present:
            r.u(8)
    return level


class ParamSet:
    """Where a VPS's or SPS's sub-layer ordering info sits, and what it says."""

    def __init__(self, nal):
        self.nal = nal
        self.kind = (nal[0] >> 1) & 0x3f
        self.rbsp = unescape(nal[2:])
        r = Reader(self.rbsp)
        self.level = self.pic_size = None
        if self.kind == VPS:
            r.u(4 + 1 + 1 + 6)
            self.max_sub_layers_minus1 = r.u(3)
            r.u(1 + 16)
            profile_tier_level(r, self.max_sub_layers_minus1)
        elif self.kind == SPS:
            r.u(4)
            self.max_sub_layers_minus1 = r.u(3)
            r.u(1)
            self.level = profile_tier_level(r, self.max_sub_layers_minus1)
            r.ue()
            if r.ue() == 3:
                r.u(1)
            self.pic_size = r.ue() * r.ue()
            if r.u(1):
                for _ in range(4):
                    r.ue()
            for _ in range(3):
                r.ue()
        else:
            raise ValueError(f'NAL type {self.kind} is not a VPS or SPS')
        self.ordering_present = r.u(1)
        self.start = r.pos
        first = 0 if self.ordering_present else self.max_sub_layers_minus1
        self.limits = tuple((r.ue(), r.ue(), r.ue()) for _ in range(first, self.max_sub_layers_minus1 + 1))
        self.end = r.pos

    def layout(self):
        return (self.max_sub_layers_minus1, self.ordering_present)

    def with_limits(self, limits):
        w = Writer()
        w.copy(self.rbsp, 0, self.start)
        for triple in limits:
            for v in triple:
                w.ue(v)
        w.copy(self.rbsp, self.end, stop_bit(self.rbsp))
        return self.nal[:2] + escape(w.rbsp())


def combine(a, b):
    """The smallest limits both a and b meet, per sub-layer."""
    out = []
    for (d1, r1, l1), (d2, r2, l2) in zip(a, b):
        r = max(r1, r2)
        if l1 == 0 or l2 == 0:
            latency = 0  # 0 means no latency limit
        else:
            # SpsMaxLatencyPictures = reorder + latency_increase_plus1 - 1
            latency = max(r1 + l1 - 1, r2 + l2 - 1) - r + 1
        out.append((max(d1, d2), r, latency))
    return tuple(out)


def max_dpb_size(level, pic_size):
    """MaxDpbSize for a picture size at a level (H.265 A.4.2, maxDpbPicBuf 6)."""
    luma = MAX_LUMA_PS[level]
    if pic_size <= luma >> 2:
        return 16
    if pic_size <= luma >> 1:
        return 12
    if pic_size <= (3 * luma) >> 2:
        return 8
    return 6


def format_limits(limits):
    return ' '.join(','.join(map(str, t)) for t in limits)


def parse_limits(text):
    return tuple(tuple(int(v) for v in t.split(',')) for t in text.split())


def param_sets(path):
    """The SPS and VPS of path's decoder configuration."""
    units, _ = configuration(open(path, 'rb').read())
    if len(units.get(SPS, [])) != 1 or len(units.get(VPS, [])) != 1:
        raise Declined(f'{path} does not carry exactly one VPS and one SPS in its decoder configuration')
    return ParamSet(units[SPS][0]), ParamSet(units[VPS][0])


# --- Commands ----------------------------------------------------------------

def cmd_limits(path):
    sys.stdout.write(format_limits(param_sets(path)[0].limits) + '\n')


def cmd_target(paths):
    sets = []
    for path in paths:
        sps, vps = param_sets(path)
        if len(vps.limits) != len(sps.limits):
            raise Declined(f'{path}: its VPS and SPS describe different temporal sub-layers')
        sets.append((path, sps))
    layouts = {s.layout() for _, s in sets}
    if len(layouts) != 1:
        raise Declined("the masters' SPS differ in temporal sub-layers, so their limits cannot be matched")
    target = sets[0][1].limits
    for _, s in sets[1:]:
        target = combine(target, s.limits)
    for path, s in sets:
        if s.limits == target:
            continue
        if s.level not in MAX_LUMA_PS:
            raise Declined(f'{path}: unknown level {s.level}, so its picture buffer cannot be raised safely')
        cap = max_dpb_size(s.level, s.pic_size)
        if any(d + 1 > cap for d, _, _ in target):
            raise Declined(f'{path}: raising its picture buffer to {format_limits(target)} '
                           f'exceeds the {cap} pictures its level allows')
    sys.stdout.write(format_limits(target) + '\n')


def cmd_inband(path):
    d = open(path, 'rb').read()
    units, _ = configuration(d)
    found = inband(d)
    for unit in found:
        if unit not in units.get((unit[0] >> 1) & 0x3f, []):
            raise Declined(f'{path} carries in-band parameter sets other than its decoder configuration')
    sys.stdout.write(('same' if found else 'none') + '\n')


def trace_fields(path):
    """name=value of every parameter-set field ffmpeg reads before the first packet."""
    out = subprocess.run(['ffmpeg', '-nostdin', '-v', 'trace', '-i', path, '-map', '0:v:0', '-c', 'copy',
                          '-bsf:v', 'trace_headers', '-frames:v', '1', '-f', 'null', '-'],
                         capture_output=True, text=True, errors='replace').stderr
    fields = []
    for line in out.splitlines():
        if 'trace_headers' not in line:
            continue
        if 'Packet:' in line:
            break
        words = line.split()
        for i, w in enumerate(words):
            if w == '=' and i >= 2:
                fields.append(f'{words[i - 2]}={words[i + 1]}')
    return fields


RAISED_FIELD = re.compile(r'^(vps|sps)_max_(dec_pic_buffering_minus1|num_reorder_pics|latency_increase_plus1)\[')


def cmd_raise(src, dst, text):
    target = parse_limits(text)
    d = open(src, 'rb').read()
    moov, found, _, path = hevc_track(d)
    # The configuration grows; no media data may sit after it.
    for _, stbl, _ in found:
        if any(off >= moov[0] for off in chunk_offsets(d, stbl)):
            raise ValueError(f'{src}: media data after moov; remux it with ffmpeg first')
    if any((u[0] >> 1) & 0x3f in (VPS, SPS) for u in inband(d)):
        raise ValueError(f'{src}: in-band VPS/SPS would override the raised ones; strip them first')
    off, hdr, size = path[-1]
    if hdr != 8 or any(b[1] != 8 for b in path[:-1]):
        raise ValueError(f'{src}: 64-bit boxes around hvcC')
    head, arrays = parse_hvcc(d[off + hdr:off + size])
    new_arrays = []
    for kind, units in arrays:
        if (kind & 0x3f) in (VPS, SPS):
            rewritten = []
            for unit in units:
                ps = ParamSet(unit)
                if len(ps.limits) != len(target):
                    raise ValueError(f'{src}: {len(ps.limits)} sub-layer entries, target has {len(target)}')
                # The VPS must allow at least what the SPS declares.
                want = target if ps.kind == SPS else combine(ps.limits, target)
                if combine(ps.limits, want) != want:
                    raise ValueError(f'{src}: {format_limits(ps.limits)} cannot be raised to {format_limits(want)}')
                unit = ps.with_limits(want)
                if ParamSet(unit).limits != want:
                    raise ValueError(f'{src}: the rewrite did not take')
                rewritten.append(unit)
            units = rewritten
        new_arrays.append((kind, units))
    payload = build_hvcc(head, new_arrays)
    delta = 8 + len(payload) - size
    out = bytearray(d[:off]) + struct.pack('>I4s', 8 + len(payload), b'hvcC') + payload + d[off + size:]
    for box_off, _, box_size in path[:-1]:
        struct.pack_into('>I', out, box_off, box_size + delta)
    with open(dst, 'wb') as f:
        f.write(out)

    before = [f for f in trace_fields(src) if not RAISED_FIELD.match(f)]
    after = [f for f in trace_fields(dst) if not RAISED_FIELD.match(f)]
    # Longer codes shift the stop bit; the alignment bits after it may change.
    padding = 'rbsp_alignment_zero_bit=0'
    if not before or [f for f in before if f != padding] != [f for f in after if f != padding]:
        os.remove(dst)
        raise ValueError(f'{dst}: other parameter-set fields changed; refusing the rewrite')


def main(argv):
    logging.basicConfig(format='%(message)s', level=logging.INFO)
    try:
        if len(argv) == 2 and argv[0] == 'limits':
            cmd_limits(argv[1])
        elif len(argv) >= 2 and argv[0] == 'target':
            cmd_target(argv[1:])
        elif len(argv) == 2 and argv[0] == 'inband':
            cmd_inband(argv[1])
        elif len(argv) == 4 and argv[0] == 'raise':
            cmd_raise(*argv[1:])
        else:
            sys.stderr.write(__doc__)
            return 2
    except Declined as e:
        logger.error('%s', e)
        return 3
    except (OSError, ValueError, KeyError, IndexError, struct.error) as e:
        logger.error('hevc-limits: %s', e)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
