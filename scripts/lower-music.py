#!/usr/bin/env python3
"""Lower the background music of a merged file; run it through lower-music.sh.

Two models split the audio. A vocal model (MelBand Roformer) takes the speech
out, then a speech/music/effects model (BandIt Plus) splits what is left. Its
music estimate is subtracted from the original mix:

    output = mix - (1 - gain) * music

so speech and sound effects stay the original samples, and a separation error
reaches the output only as far as the music is lowered. Mixing the separated
stems back together would instead put every artifact of the speech stem in the
output.

Lowering that estimate alone soon stops helping, because music also hides in
the other two stems:

- In the speech stem, under the dialogue. BandIt runs on that stem as well and
  its music part is lowered too, but by LEAK_DB at most: some of it is speech,
  and speech recognition got worse beyond that.
- In the effects stem, as sustained bass. Real effects have content above
  300 Hz, so effects that have almost none over a second count as music.

The film is processed in blocks, so memory use does not grow with its length.
Each block carries a margin wider than the models and filters look, and starts
on a common multiple of the models' hops, so the blocks join without a seam.
"""
import argparse
import contextlib
import itertools
import os
import signal
import subprocess
import sys
import tempfile
import time
import types
import warnings

import numpy as np
import torch
import yaml
from scipy.ndimage import uniform_filter1d
from scipy.signal import butter, sosfiltfilt

RATE = 44100            # both models are trained at this rate
GRID = 12 * RATE        # common multiple of the models' hops (4 s and 1.5 s)
MARGIN = 2 * GRID       # context on each side; the chain of models looks 14 s
BLOCK = 50 * GRID       # 10 minutes
BATCH = 8
LEAK_DB = 12
AUDIO_BITRATE = "192k"  # as in ohg's merge


class ConfigLoader(yaml.SafeLoader):
    """SafeLoader that also reads the tuples in the model configurations."""


ConfigLoader.add_constructor("tag:yaml.org,2002:python/tuple",
                             lambda loader, node: tuple(loader.construct_sequence(node)))


class Separator:
    """One model with its overlap-add settings."""

    def __init__(self, home, kind):
        code = os.path.join(home, "code")
        if code not in sys.path:
            sys.path.insert(0, code)
        if kind == "bandit":
            # models.bandit.core imports the whole training stack; register the
            # package without running its __init__.
            package = types.ModuleType("models.bandit.core")
            package.__path__ = [os.path.join(code, "models/bandit/core")]
            sys.modules["models.bandit.core"] = package
            from models.bandit.core.model import MultiMaskMultiSourceBandSplitRNNSimple as Model
            config, weights = "config_dnr_bandit_bsrnn_multi_mus64.yaml", "bandit_plus.ckpt"
        else:
            from models.bs_roformer.mel_band_roformer import MelBandRoformer as Model
            config, weights = "KimberleyJensen/config_vocals_mel_band_roformer_kj.yaml", "mel_band_roformer.ckpt"
        with open(os.path.join(code, "configs", config), encoding="utf-8") as f:
            cfg = yaml.load(f, ConfigLoader)
        # weights_only: a checkpoint is a pickle and must not run code.
        state = torch.load(os.path.join(home, "models", weights), map_location="cpu", weights_only=True)
        self.model = Model(**cfg["model"])
        self.model.load_state_dict(state.get("state_dict", state.get("state", state)))
        self.model.cuda().eval()
        self.stems = cfg["training"]["instruments"] if kind == "bandit" else ["speech"]
        self.chunk = cfg["audio"]["chunk_size"]
        self.hop = self.chunk // cfg["inference"]["num_overlap"]
        self.window = torch.hann_window(self.chunk).cuda() + 1e-4

    @torch.inference_mode()
    def __call__(self, mix):
        """Split mix (channels, samples) into {stem: (channels, samples)}."""
        total = torch.zeros(len(self.stems), *mix.shape, device="cuda")
        weight = torch.zeros(mix.shape[1], device="cuda")
        starts = range(0, mix.shape[1] - self.chunk + 1, self.hop)
        for i in range(0, len(starts), BATCH):
            batch = starts[i:i + BATCH]
            with torch.autocast("cuda", dtype=torch.float16):
                out = self.model(torch.stack([mix[:, s:s + self.chunk] for s in batch]))
            if isinstance(out, dict):
                out = torch.stack([out[stem] for stem in self.stems], 1)
            elif out.dim() == 3:
                out = out[:, None]
            for s, stems in zip(batch, out.float()):
                total[:, :, s:s + self.chunk] += stems * self.window
                weight[s:s + self.chunk] += self.window
        return dict(zip(self.stems, total / weight))


def sustained_bass(effects):
    """The part of the effects (samples, channels) that is really music."""
    low = sosfiltfilt(butter(4, 300, fs=RATE, output="sos"), effects, axis=0)

    def power(x):
        return uniform_filter1d((x ** 2).mean(1), RATE) + 1e-9

    # Fades from music to effect as the content above 300 Hz rises from 24 to
    # 16 dB below the bass.
    ratio = 10 * np.log10(power(effects - low) / power(low))
    return (1 - np.clip((ratio + 24) / 8, 0, 1))[:, None] * effects


def lower_music(mix, vocals, bandit, music_db):
    """mix (samples, channels) with its music lowered by music_db."""
    x = torch.from_numpy(mix.T.copy()).cuda()
    speech = vocals(x)["speech"]
    rest = bandit(x - speech)
    leak = bandit(speech)["music"].T.cpu().numpy()
    music = rest["music"].T.cpu().numpy() + sustained_bass(rest["effects"].T.cpu().numpy())
    out = mix - (1 - 10 ** (-music_db / 20)) * music - (1 - 10 ** (-min(music_db, LEAK_DB) / 20)) * leak
    if not np.isfinite(out).all():
        raise RuntimeError("the separation produced invalid samples")
    return out.astype("<f4")


def blocks(read):
    """Yield (window, count): count new samples, with MARGIN before and at least MARGIN after them."""
    buf = np.concatenate([np.zeros((MARGIN, 2), "<f4"), read(BLOCK + MARGIN)])
    while len(buf) > MARGIN:
        length = min(MARGIN + BLOCK + MARGIN, -(-(len(buf) + MARGIN) // GRID) * GRID)
        window = np.zeros((length, 2), "<f4")
        window[:min(len(buf), length)] = buf[:length]
        yield window, min(len(buf) - MARGIN, BLOCK)
        buf = np.concatenate([buf[BLOCK:], read(BLOCK)])


def probe(path, stream, entries):
    out = subprocess.run(["ffprobe", "-v", "error", "-select_streams", stream, "-show_entries", f"stream={entries}",
                          "-of", "default=nw=1:nk=1", "-i", path], check=True, stdout=subprocess.PIPE, text=True).stdout
    return out.split()


def video_packets(path):
    """Start hashing every video packet with its timestamps."""
    return subprocess.Popen(["ffmpeg", "-v", "error", "-nostdin", "-i", path, "-map", "0:v:0", "-c", "copy",
                             "-f", "framehash", "-hash", "md5", "-"], stdout=subprocess.PIPE)


def verify(source, result, samples):
    a, b = video_packets(source), video_packets(result)
    same = all(x == y for x, y in itertools.zip_longest(a.stdout, b.stdout))
    a.stdout.close()
    b.stdout.close()
    if a.wait() or b.wait() or not same:
        raise RuntimeError("the output's video differs from the input's")
    if probe(source, "v:0", "codec_tag_string") != probe(result, "v:0", "codec_tag_string"):
        raise RuntimeError("the output's video tag differs from the input's")
    duration = float(probe(result, "a:0", "duration")[0])
    if abs(duration - samples / RATE) > 0.001:
        raise RuntimeError(f"the output has {duration:.3f} s of audio, want {samples / RATE:.3f} s")


def process(args, tmp):
    children = []
    try:
        decoder = subprocess.Popen(["ffmpeg", "-v", "error", "-nostdin", "-i", args.input, "-map", "0:a:0",
                                    "-af", "aresample=async=1:first_pts=0", "-ar", str(RATE), "-ac", "2",
                                    "-f", "f32le", "-"], stdout=subprocess.PIPE)
        children.append(decoder)
        # The movie timescale counts samples, so the audio edit list keeps its
        # exact length (see internal/media/concat.go).
        encoder = subprocess.Popen(["ffmpeg", "-v", "error", "-y", "-i", args.input, "-f", "f32le", "-ar", str(RATE),
                                    "-ac", "2", "-i", "pipe:0", "-map", "0:v:0", "-map", "1:a:0", "-c:v", "copy",
                                    "-c:a", "aac", "-b:a", AUDIO_BITRATE, "-movie_timescale", str(RATE),
                                    "-f", "mp4", tmp], stdin=subprocess.PIPE)
        children.append(encoder)
        vocals, bandit = Separator(args.home, "vocals"), Separator(args.home, "bandit")
        duration = float(probe(args.input, "a:0", "duration")[0])
        done, start = 0, time.monotonic()

        def read(count):
            return np.frombuffer(decoder.stdout.read(count * 8), "<f4").reshape(-1, 2)

        for window, count in blocks(read):
            out = lower_music(window, vocals, bandit, args.music_db)
            encoder.stdin.write(out[MARGIN:MARGIN + count].tobytes())
            done += count
            print(f"music lowered in {done / RATE / 60:.1f} of {duration / 60:.1f} min "
                  f"({time.monotonic() - start:.0f} s)", file=sys.stderr, flush=True)
        encoder.stdin.close()
        if decoder.wait() or encoder.wait():
            raise RuntimeError("ffmpeg failed (see above)")
        if abs(done / RATE - duration) > 0.05:
            raise RuntimeError(f"decoded {done / RATE:.3f} s of audio, want {duration:.3f} s")
    finally:
        for child in children:
            if child.poll() is None:
                child.kill()
                child.wait()
    verify(args.input, tmp, done)


def main():
    parser = argparse.ArgumentParser(prog="lower-music.sh")
    parser.add_argument("--home", required=True, help=argparse.SUPPRESS)
    parser.add_argument("--music-db", type=float, default=20, help="how far to lower the music (default 20)")
    parser.add_argument("input")
    parser.add_argument("output", nargs="?")
    args = parser.parse_args()
    if not 0 < args.music_db <= 60:
        parser.error("--music-db must be above 0 and at most 60")
    # A path that starts with "-" must not reach ffmpeg as an option.
    args.input = os.path.abspath(args.input)
    output = os.path.abspath(args.output or os.path.splitext(args.input)[0] + "_音乐减弱.mp4")
    if os.path.lexists(output):
        sys.exit(f"{output}: file already exists")
    if not torch.cuda.is_available():
        sys.exit("lowering the music needs an NVIDIA GPU that PyTorch can use")
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))
    fd, tmp = tempfile.mkstemp(prefix=".ohg-music-", suffix=".mp4", dir=os.path.dirname(output))
    os.close(fd)
    warnings.filterwarnings("ignore", message="ComplexHalf support is experimental")
    try:
        with contextlib.redirect_stdout(sys.stderr):  # the model code prints notices
            process(args, tmp)
        if os.path.lexists(output):
            sys.exit(f"{output}: file already exists")
        os.chmod(tmp, 0o644)
        os.rename(tmp, output)
    except (RuntimeError, OSError, subprocess.CalledProcessError) as err:
        sys.exit(f"lower-music: {err}")
    finally:
        if os.path.exists(tmp):
            os.remove(tmp)
    print(f"music lowered\t{output}")


if __name__ == "__main__":
    main()
