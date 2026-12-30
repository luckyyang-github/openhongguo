//go:build !windows

package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/beilunyang/openhongguo/internal/protocol"
)

func TestMain(m *testing.M) {
	if os.Getenv("OHG_TEST_HELPER") == "1" {
		os.Exit(run())
	}
	os.Exit(m.Run())
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func makeStubBinDir(t *testing.T) string {
	t.Helper()
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		writeExecutable(t, filepath.Join(binDir, tool), "#!/usr/bin/env bash\nexit 0\n")
	}
	return binDir
}

func envWithOverrides(overrides map[string]string) []string {
	merged := make(map[string]string)
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			merged[k] = v
		}
	}
	// Clear wrapper configuration inherited from the developer's environment so tests stay deterministic.
	for _, key := range []string{
		"OHG", "REENCODE", "NORMALIZE", "MAX_ATTEMPTS", "RETRY_DELAY", "MAX_DELAY",
		"RETRY_FOR", "KEEP_PROXY", "KEEP_EPISODES", "KEEP_ORIGINALS", "LOWER_MUSIC", "CQ", "JOBS", "SIZE", "MAX_CROP",
	} {
		delete(merged, key)
	}
	// Tests of the re-encode path go straight to it unless they set NORMALIZE.
	merged["NORMALIZE"] = "none"
	for k, v := range overrides {
		merged[k] = v
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}

func TestDownloadSeriesAutoReencodesIncompatibleEpisodes(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	scriptPath, err := filepath.Abs("../../scripts/download-series.sh")
	if err != nil {
		t.Fatal(err)
	}
	stubBin := makeStubBinDir(t)
	basePath := stubBin + string(os.PathListSeparator) + os.Getenv("PATH")

	t.Run("reencodes resolved title dir without --dir and merges immediately", func(t *testing.T) {
		workDir := t.TempDir()
		stateDir := t.TempDir()
		ohgPath := filepath.Join(stateDir, "stub-ohg")
		reencodePath := filepath.Join(stateDir, "stub-reencode")
		countFile := filepath.Join(stateDir, "ohg-count")
		markerFile := filepath.Join(stateDir, "reencoded")
		argLog := filepath.Join(stateDir, "reencode-args.txt")

		writeExecutable(t, ohgPath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
count=0
[ -f %s ] && count=$(cat %s)
count=$((count + 1))
printf '%%s' "$count" > %s
epdir="某剧 [第一部]/第7季"
if [ "$count" -eq 1 ]; then
    mkdir -p "$epdir"
    : > "$epdir/第001集.mp4"
    : > "$epdir/第002集.mp4"
    printf '1\t%%s/第001集.mp4\t1024\n' "$epdir"
    printf '2\t%%s/第002集.mp4\texists\n' "$epdir"
    echo "ohg: cannot stream-copy 第001集.mp4 and 第002集.mp4: their stream formats differ" >&2
    exit 1
fi
[ -f %s ] || { echo "round 2 called before reencode" >&2; exit 9; }
: > "某剧 [第一部]/第7季.mp4"
printf 'merged\t某剧 [第一部]/第7季.mp4\t2 episodes\n'
`, shellSingleQuote(countFile), shellSingleQuote(countFile), shellSingleQuote(countFile), shellSingleQuote(markerFile)))

		writeExecutable(t, reencodePath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
printf '%%s\n' "$1" >> %s
[ "$1" = "某剧 [第一部]/第7季" ] || { echo "unexpected dir: $1" >&2; exit 2; }
touch %s
`, shellSingleQuote(argLog), shellSingleQuote(markerFile)))

		start := time.Now()
		cmd := exec.Command("bash", scriptPath, "7684198070774402110", "第7季")
		cmd.Dir = workDir
		cmd.Env = envWithOverrides(map[string]string{
			"PATH":        basePath,
			"OHG":         ohgPath,
			"REENCODE":    reencodePath,
			"RETRY_DELAY": "60",
		})
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("download-series.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		if elapsed := time.Since(start); elapsed >= 5*time.Second {
			t.Fatalf("expected immediate retry without backoff sleep, took %s", elapsed)
		}
		gotArgs, err := os.ReadFile(argLog)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotArgs) != "某剧 [第一部]/第7季\n" {
			t.Fatalf("reencode args = %q, want single %q", gotArgs, "某剧 [第一部]/第7季\n")
		}
		for _, want := range []string{
			"1\t某剧 [第一部]/第7季/第001集.mp4\t1024",
			"merged\t某剧 [第一部]/第7季.mp4\t2 episodes",
		} {
			if !strings.Contains(stdout.String(), want) {
				t.Fatalf("stdout missing %q:\n%s", want, stdout.String())
			}
		}
	})

	t.Run("handles dash-prefixed --dir and merged chunk stdout lines", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			dirFlag string
			args    []string
			stdout1 string
		}{
			{
				name:    "stdout after merged chunk line",
				dirFlag: "-out",
				args:    []string{"7684198070774402110", "第7季", "--dir", "-out"},
				stdout1: "merged\t-out/第7季_第001-150集.mp4\texists\n151\t-out/第7季/第151集.mp4\texists\n",
			},
			{
				name:    "empty stdout falls back to --dir before --",
				dirFlag: "-fallback",
				args:    []string{"7684198070774402110", "第7季.mp4", "--dir", "-fallback", "--", "--dir", "wrong"},
				stdout1: "",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				workDir := t.TempDir()
				stateDir := t.TempDir()
				ohgPath := filepath.Join(stateDir, "stub-ohg")
				reencodePath := filepath.Join(stateDir, "stub-reencode")
				countFile := filepath.Join(stateDir, "ohg-count")
				argLog := filepath.Join(stateDir, "reencode-args.txt")

				epDir := filepath.Join(workDir, tc.dirFlag, "第7季")
				if err := os.MkdirAll(epDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(epDir, "第151集.mp4"), nil, 0o644); err != nil {
					t.Fatal(err)
				}

				writeExecutable(t, ohgPath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
count=0
[ -f %s ] && count=$(cat %s)
count=$((count + 1))
printf '%%s' "$count" > %s
if [ "$count" -eq 1 ]; then
    printf %%b %s
    echo "ohg: cannot stream-copy 第151集.mp4 and 第152集.mp4: their stream formats differ" >&2
    exit 1
fi
exit 0
`, shellSingleQuote(countFile), shellSingleQuote(countFile), shellSingleQuote(countFile), shellSingleQuote(tc.stdout1)))

				wantArg := "./" + tc.dirFlag + "/第7季"
				writeExecutable(t, reencodePath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
printf '%%s\n' "$1" >> %s
[ "$1" = %s ] || { echo "unexpected dir: $1" >&2; exit 2; }
`, shellSingleQuote(argLog), shellSingleQuote(wantArg)))

				cmdArgs := append([]string{scriptPath}, tc.args...)
				cmd := exec.Command("bash", cmdArgs...)
				cmd.Dir = workDir
				cmd.Env = envWithOverrides(map[string]string{
					"PATH":     basePath,
					"OHG":      ohgPath,
					"REENCODE": reencodePath,
				})
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					t.Fatalf("download-series.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
				}
				gotArgs, err := os.ReadFile(argLog)
				if err != nil {
					t.Fatal(err)
				}
				if string(gotArgs) != wantArg+"\n" {
					t.Fatalf("reencode args = %q, want %q", gotArgs, wantArg+"\n")
				}
			})
		}
	})

	t.Run("stops without infinite loop if stream-copy still fails after re-encode", func(t *testing.T) {
		workDir := t.TempDir()
		stateDir := t.TempDir()
		ohgPath := filepath.Join(stateDir, "stub-ohg")
		reencodePath := filepath.Join(stateDir, "stub-reencode")
		ohgCountFile := filepath.Join(stateDir, "ohg-count")
		reencodeCountFile := filepath.Join(stateDir, "reencode-count")

		writeExecutable(t, ohgPath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
count=0
[ -f %s ] && count=$(cat %s)
count=$((count + 1))
printf '%%s' "$count" > %s
mkdir -p out/第7季
: > out/第7季/第001集.mp4
printf '1\tout/第7季/第001集.mp4\texists\n'
echo "ohg: cannot stream-copy 第001集.mp4 and 第002集.mp4: their stream formats differ" >&2
exit 1
`, shellSingleQuote(ohgCountFile), shellSingleQuote(ohgCountFile), shellSingleQuote(ohgCountFile)))

		writeExecutable(t, reencodePath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
count=0
[ -f %s ] && count=$(cat %s)
count=$((count + 1))
printf '%%s' "$count" > %s
`, shellSingleQuote(reencodeCountFile), shellSingleQuote(reencodeCountFile), shellSingleQuote(reencodeCountFile)))

		cmd := exec.Command("bash", scriptPath, "7684198070774402110", "第7季", "--dir", "out")
		cmd.Dir = workDir
		cmd.Env = envWithOverrides(map[string]string{
			"PATH":     basePath,
			"OHG":      ohgPath,
			"REENCODE": reencodePath,
		})
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("expected exit 1, got err=%v\nstderr:\n%s", err, stderr.String())
		}
		if got, _ := os.ReadFile(reencodeCountFile); string(got) != "1" {
			t.Fatalf("reencode count = %q, want 1", got)
		}
		if got, _ := os.ReadFile(ohgCountFile); string(got) != "2" {
			t.Fatalf("ohg count = %q, want 2", got)
		}
		if !strings.Contains(stderr.String(), "still cannot stream-copy after re-encoding") {
			t.Fatalf("stderr missing loop-guard message:\n%s", stderr.String())
		}
	})

	t.Run("propagates non-zero exit when re-encode fails", func(t *testing.T) {
		workDir := t.TempDir()
		stateDir := t.TempDir()
		ohgPath := filepath.Join(stateDir, "stub-ohg")
		reencodePath := filepath.Join(stateDir, "stub-reencode")
		ohgCountFile := filepath.Join(stateDir, "ohg-count")

		writeExecutable(t, ohgPath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
count=0
[ -f %s ] && count=$(cat %s)
count=$((count + 1))
printf '%%s' "$count" > %s
mkdir -p out/第7季
: > out/第7季/第001集.mp4
printf '1\tout/第7季/第001集.mp4\texists\n'
echo "ohg: cannot stream-copy 第001集.mp4 and 第002集.mp4: their stream formats differ" >&2
exit 1
`, shellSingleQuote(ohgCountFile), shellSingleQuote(ohgCountFile), shellSingleQuote(ohgCountFile)))

		writeExecutable(t, reencodePath, `#!/usr/bin/env bash
echo "hevc_nvenc is not usable" >&2
exit 1
`)

		cmd := exec.Command("bash", scriptPath, "7684198070774402110", "第7季", "--dir", "out")
		cmd.Dir = workDir
		cmd.Env = envWithOverrides(map[string]string{
			"PATH":     basePath,
			"OHG":      ohgPath,
			"REENCODE": reencodePath,
		})
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("expected exit 1, got err=%v\nstderr:\n%s", err, stderr.String())
		}
		if got, _ := os.ReadFile(ohgCountFile); string(got) != "1" {
			t.Fatalf("ohg count = %q, want 1", got)
		}
		if !strings.Contains(stderr.String(), "re-encode failed (exit 1)") {
			t.Fatalf("stderr missing re-encode failure message:\n%s", stderr.String())
		}
	})

	t.Run("forwards SIGTERM to running re-encode and cleans up", func(t *testing.T) {
		workDir := t.TempDir()
		stateDir := t.TempDir()
		ohgPath := filepath.Join(stateDir, "stub-ohg")
		reencodePath := filepath.Join(stateDir, "stub-reencode")
		startedFile := filepath.Join(stateDir, "started")
		cleanedFile := filepath.Join(stateDir, "cleaned")

		writeExecutable(t, ohgPath, `#!/usr/bin/env bash
set -euo pipefail
mkdir -p out/第7季
: > out/第7季/第001集.mp4
printf '1\tout/第7季/第001集.mp4\texists\n'
echo "ohg: cannot stream-copy 第001集.mp4 and 第002集.mp4: their stream formats differ" >&2
exit 1
`)

		writeExecutable(t, reencodePath, fmt.Sprintf(`#!/usr/bin/env bash
set -uo pipefail
sleep_pid=
on_term() {
    [ -n "$sleep_pid" ] && kill -TERM "$sleep_pid" 2>/dev/null && wait "$sleep_pid" 2>/dev/null
    touch %s
    exit 130
}
trap on_term INT TERM
touch %s
sleep 30 &
sleep_pid=$!
wait "$sleep_pid"
`, shellSingleQuote(cleanedFile), shellSingleQuote(startedFile)))

		cmd := exec.Command("bash", scriptPath, "7684198070774402110", "第7季", "--dir", "out")
		cmd.Dir = workDir
		cmd.Env = envWithOverrides(map[string]string{
			"PATH":     basePath,
			"OHG":      ohgPath,
			"REENCODE": reencodePath,
		})
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(startedFile); err == nil {
				break
			}
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatalf("timed out waiting for re-encode to start\nstderr:\n%s", stderr.String())
			}
			time.Sleep(20 * time.Millisecond)
		}

		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatal(err)
		}

		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()
		var waitErr error
		select {
		case waitErr = <-waitCh:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-waitCh
			t.Fatalf("timed out waiting for download-series.sh to exit after SIGTERM\nstderr:\n%s", stderr.String())
		}

		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 130 {
			t.Fatalf("expected exit 130 after SIGTERM, got err=%v\nstderr:\n%s", waitErr, stderr.String())
		}
		if _, err := os.Stat(cleanedFile); err != nil {
			t.Fatalf("expected re-encode cleanup marker %s: %v\nstderr:\n%s", cleanedFile, err, stderr.String())
		}
	})

	t.Run("respects MAX_ATTEMPTS=1 instead of triggering auto re-encode round", func(t *testing.T) {
		workDir := t.TempDir()
		stateDir := t.TempDir()
		ohgPath := filepath.Join(stateDir, "stub-ohg")
		reencodePath := filepath.Join(stateDir, "stub-reencode")
		reencodeCalled := filepath.Join(stateDir, "reencoded")

		writeExecutable(t, ohgPath, `#!/usr/bin/env bash
set -euo pipefail
mkdir -p out/第7季
: > out/第7季/第001集.mp4
printf '1\tout/第7季/第001集.mp4\texists\n'
echo "ohg: cannot stream-copy 第001集.mp4 and 第002集.mp4: their stream formats differ" >&2
exit 1
`)
		writeExecutable(t, reencodePath, fmt.Sprintf(`#!/usr/bin/env bash
touch %s
`, shellSingleQuote(reencodeCalled)))

		cmd := exec.Command("bash", scriptPath, "7684198070774402110", "第7季", "--dir", "out")
		cmd.Dir = workDir
		cmd.Env = envWithOverrides(map[string]string{
			"PATH":         basePath,
			"OHG":          ohgPath,
			"REENCODE":     reencodePath,
			"MAX_ATTEMPTS": "1",
		})
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("expected exit 1, got err=%v\nstderr:\n%s", err, stderr.String())
		}
		if _, err := os.Stat(reencodeCalled); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("reencode ran despite MAX_ATTEMPTS=1")
		}
		if !strings.Contains(stderr.String(), "giving up after 1 round(s)") {
			t.Fatalf("stderr missing max attempts message:\n%s", stderr.String())
		}
	})
}

// A format mismatch first runs the lossless normalize step; only its exit 3
// (episodes left untouched, re-encoding needed) leads to re-encoding.
func TestDownloadSeriesNormalizesBeforeReencoding(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	scriptPath, err := filepath.Abs("../../scripts/download-series.sh")
	if err != nil {
		t.Fatal(err)
	}
	basePath := makeStubBinDir(t) + string(os.PathListSeparator) + os.Getenv("PATH")
	for _, tc := range []struct {
		name          string
		normalizeExit int
		alwaysFail    bool
		wantExit      int
		wantReencode  string
		wantStderr    string
	}{
		{name: "normalized episodes merge without re-encoding", normalizeExit: 0, wantStderr: "=== normalize complete; resuming merge ==="},
		{name: "exit 3 falls back to re-encoding", normalizeExit: 3, wantReencode: "1", wantStderr: "=== re-encode complete; resuming merge ==="},
		{name: "still mismatched after normalizing stops", normalizeExit: 0, alwaysFail: true, wantExit: 1, wantStderr: "still cannot stream-copy after normalizing"},
		{name: "normalize failure stops", normalizeExit: 1, wantExit: 1, wantStderr: "normalize failed (exit 1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			stateDir := t.TempDir()
			ohgPath := filepath.Join(stateDir, "stub-ohg")
			normalizePath := filepath.Join(stateDir, "stub-normalize")
			reencodePath := filepath.Join(stateDir, "stub-reencode")
			ohgCount := filepath.Join(stateDir, "ohg-count")
			normalizeLog := filepath.Join(stateDir, "normalize-args")
			reencodeCount := filepath.Join(stateDir, "reencode-count")
			alwaysFail := "0"
			if tc.alwaysFail {
				alwaysFail = "1"
			}
			writeExecutable(t, ohgPath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
count=0
[ -f %[1]s ] && count=$(cat %[1]s)
count=$((count + 1))
printf '%%s' "$count" > %[1]s
if [ "$count" -eq 1 ] || [ %[2]s = 1 ]; then
    mkdir -p out/第7季
    : > out/第7季/第001集.mp4
    printf '1\tout/第7季/第001集.mp4\texists\n'
    echo "ohg: cannot stream-copy 第001集.mp4 and 第002集.mp4: their stream formats differ" >&2
    exit 1
fi
`, shellSingleQuote(ohgCount), alwaysFail))
			writeExecutable(t, normalizePath, fmt.Sprintf("#!/usr/bin/env bash\nprintf '%%s\\n' \"$1\" >> %s\nexit %d\n",
				shellSingleQuote(normalizeLog), tc.normalizeExit))
			writeExecutable(t, reencodePath, fmt.Sprintf(`#!/usr/bin/env bash
count=0
[ -f %[1]s ] && count=$(cat %[1]s)
printf '%%s' $((count + 1)) > %[1]s
`, shellSingleQuote(reencodeCount)))

			cmd := exec.Command("bash", scriptPath, "7684198070774402110", "第7季", "--dir", "out")
			cmd.Dir = workDir
			cmd.Env = envWithOverrides(map[string]string{
				"PATH":      basePath,
				"OHG":       ohgPath,
				"NORMALIZE": normalizePath,
				"REENCODE":  reencodePath,
			})
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err := cmd.Run()
			exit := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exit = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if exit != tc.wantExit {
				t.Fatalf("exit %d, want %d\nstderr:\n%s", exit, tc.wantExit, stderr.String())
			}
			if got, _ := os.ReadFile(normalizeLog); string(got) != "out/第7季\n" {
				t.Fatalf("normalize args = %q, want one run on out/第7季", got)
			}
			if got, _ := os.ReadFile(reencodeCount); string(got) != tc.wantReencode {
				t.Fatalf("re-encode runs = %q, want %q", got, tc.wantReencode)
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("stderr missing %q:\n%s", tc.wantStderr, stderr.String())
			}
		})
	}
}

// Once every merge is done the originals of the merged episodes go, including
// those in a part an earlier run merged. An original whose episode is still
// there or mid-swap, one outside the selection, and files the scripts did not
// put there stay.
func TestDownloadSeriesDeletesMergedOriginals(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	scriptPath, err := filepath.Abs("../../scripts/download-series.sh")
	if err != nil {
		t.Fatal(err)
	}
	basePath := makeStubBinDir(t) + string(os.PathListSeparator) + os.Getenv("PATH")
	const deleted = "merged\t-out/第7季_第001-008集.mp4\texists\n" +
		"9\t-out/第7季/第009集.mp4\t1024\n" +
		"merged\t-out/第7季_第009集.mp4\t1 episodes\n" +
		"verified\t-out/第7季_第009集.mp4\n" +
		"9\t-out/第7季/第009集.mp4\tdeleted\n"
	merged := []string{"originals/第001集.mp4", "originals/第008集.mp4", "originals/第009集.mp4"}
	unmerged := []string{
		"第003集.mp4", "originals/第003集.mp4",
		".第004集.mp4.reencode.mp4", "originals/第004集.mp4",
		".第005集.mp4.normalize.mp4", "originals/第005集.mp4",
		"originals/第006集 备份.mp4", "originals/notes.txt",
		"originals/第010集.mp4", // kept from another selection
	}
	both := append(append([]string{}, merged...), unmerged...)
	for _, tc := range []struct {
		name   string
		env    map[string]string
		stdout string
		exit   int
		files  []string
		want   []string
	}{
		{name: "all merged removes the directory", stdout: deleted, files: merged},
		{name: "unselected, unmerged and foreign files stay", stdout: deleted, files: both, want: unmerged},
		{name: "KEEP_ORIGINALS keeps them", env: map[string]string{"KEEP_ORIGINALS": "1"}, stdout: deleted, files: merged, want: merged},
		{name: "no episode deleted", env: map[string]string{"KEEP_EPISODES": "1"}, stdout: "9\t-out/第7季/第009集.mp4\texists\n", files: merged, want: merged},
		{name: "failed round", stdout: deleted, exit: 1, files: merged, want: merged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			episodeDir := filepath.Join(workDir, "-out", "第7季")
			for _, name := range tc.files {
				path := filepath.Join(episodeDir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ohgPath := filepath.Join(t.TempDir(), "stub-ohg")
			writeExecutable(t, ohgPath, fmt.Sprintf("#!/usr/bin/env bash\nprintf %%s %s\nexit %d\n", shellSingleQuote(tc.stdout), tc.exit))

			env := map[string]string{"PATH": basePath, "OHG": ohgPath, "MAX_ATTEMPTS": "1"}
			for k, v := range tc.env {
				env[k] = v
			}
			cmd := exec.Command("bash", scriptPath, "7684198070774402110", "第7季", "--dir", "-out")
			cmd.Dir = workDir
			cmd.Env = envWithOverrides(env)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			_ = cmd.Run()
			if got := cmd.ProcessState.ExitCode(); got != tc.exit {
				t.Fatalf("exit %d, want %d\nstderr:\n%s", got, tc.exit, stderr.String())
			}

			var got []string
			err := filepath.WalkDir(episodeDir, func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					rel, _ := filepath.Rel(episodeDir, path)
					got = append(got, rel)
				}
				return err
			})
			if len(tc.want) == 0 {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("episode directory left with %q, err=%v\nstderr:\n%s", got, err, stderr.String())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := append([]string{}, tc.want...)
			sort.Strings(want)
			sort.Strings(got)
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("files left %q, want %q\nstderr:\n%s", got, want, stderr.String())
			}
		})
	}
}

// requireNVENC skips a test that runs reencode-episodes.sh for real where its
// tools or a usable NVENC device are missing.
func requireNVENC(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"bash", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	probe := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i", "color=s=256x256:d=0.2", "-c:v", "hevc_nvenc", "-f", "null", "-")
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("hevc_nvenc is not usable: %v (%s)", err, strings.TrimSpace(string(out)))
	}
}

// A 25 fps frame is 614.4 ticks of a 30 fps master's 1/15360 time base. With
// the edit list in milliseconds, episodes of some lengths came out 1 ms short
// and failed the script's duration check on every run.
func TestReencodeEpisodesKeepsDurationAcrossTimeBasesGPU(t *testing.T) {
	requireNVENC(t)
	scriptPath, err := filepath.Abs("../../scripts/reencode-episodes.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	genClip := func(name string, rate, frames int) {
		t.Helper()
		cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-y",
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=s=256x256:r=%d", rate),
			"-frames:v", strconv.Itoa(frames), "-c:v", "hevc_nvenc", "-tag:v", "hvc1", filepath.Join(dir, name))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate clip %s: %v\n%s", name, err, out)
		}
	}
	// The first episode sets the 1/15360 target. The others cover every
	// remainder of a frame count against the 5 frames that make whole ticks.
	genClip("第001集.mp4", 30, 30)
	want := map[string]float64{"第001集.mp4": 1}
	for i := range 5 {
		name := fmt.Sprintf("第%03d集.mp4", i+2)
		genClip(name, 25, 50+i)
		want[name] = float64(50+i) / 25
	}

	cmd := exec.Command("bash", scriptPath, dir)
	cmd.Env = envWithOverrides(map[string]string{"JOBS": "2"})
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("reencode-episodes.sh failed: %v\n%s", err, out)
	}
	for name, seconds := range want {
		out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=time_base,duration", "-of", "csv=p=0", filepath.Join(dir, name)).Output()
		if err != nil {
			t.Fatalf("ffprobe %s: %v", name, err)
		}
		timeBase, raw, _ := strings.Cut(strings.TrimSpace(string(out)), ",")
		got, err := strconv.ParseFloat(raw, 64)
		// One tick of rounding, not a millisecond.
		if err != nil || timeBase != "1/15360" || got < seconds-1.0/15360 || got > seconds+1.0/15360 {
			t.Errorf("%s: time base and duration %q, want 1/15360 and %gs within a tick", name, strings.TrimSpace(string(out)), seconds)
		}
	}
}

func TestDownloadSeriesAutoReencodesEndToEndGPU(t *testing.T) {
	requireNVENC(t)

	scriptPath, err := filepath.Abs("../../scripts/download-series.sh")
	if err != nil {
		t.Fatal(err)
	}
	registerResp, err := os.ReadFile("../../testdata/protocol/register-response.json")
	if err != nil {
		t.Fatal(err)
	}

	clipsDir := t.TempDir()
	ep1Clip := filepath.Join(clipsDir, "ep1.mp4")
	ep2Clip := filepath.Join(clipsDir, "ep2.mp4")
	genClip := func(outPath, size, rate, sampleRate string) {
		t.Helper()
		cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-y",
			"-f", "lavfi", "-i", fmt.Sprintf("color=c=blue:s=%s:r=%s:d=1", size, rate),
			"-f", "lavfi", "-i", fmt.Sprintf("sine=d=1.02:sample_rate=%s", sampleRate),
			"-c:v", "hevc_nvenc", "-tag:v", "hvc1", "-c:a", "aac", outPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate clip %s: %v\n%s", outPath, err, out)
		}
	}
	genClip(ep1Clip, "256x256", "25", "44100")
	genClip(ep2Clip, "256x258", "30", "48000")

	ep1Bytes, err := os.ReadFile(ep1Clip)
	if err != nil {
		t.Fatal(err)
	}
	ep2Bytes, err := os.ReadFile(ep2Clip)
	if err != nil {
		t.Fatal(err)
	}

	const (
		seriesID    = "7100000000000101"
		seriesTitle = "Fixture Mixed Masters"
		ep1ID       = "7100000000000201"
		ep2ID       = "7100000000000202"
	)

	seriesResp, err := json.Marshal(map[string]any{
		"code":    0,
		"message": "ok",
		"data": map[string]any{
			"video_data": map[string]any{
				"series_id":      7100000000000101,
				"series_id_str":  seriesID,
				"series_title":   seriesTitle,
				"episode_cnt":    2,
				"content_type":   1,
				"video_platform": 3,
				"video_list": []map[string]any{
					{
						"vid":          ep1ID,
						"vid_index":    1,
						"title":        "Episode One",
						"duration":     1,
						"series_id":    seriesID,
						"disable_play": false,
					},
					{
						"vid":          ep2ID,
						"vid_index":    2,
						"title":        "Episode Two",
						"duration":     1,
						"series_id":    seriesID,
						"disable_play": false,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case protocol.PathRegister:
			http.SetCookie(w, &http.Cookie{Name: "ttreq", Value: "fixture-ticket", Path: "/"})
			_, _ = w.Write(registerResp)
		case protocol.PathSeries:
			_, _ = w.Write(seriesResp)
		case protocol.PathPlaybackV5, protocol.PathPlayback:
			var reader io.Reader = r.Body
			if r.Header.Get("Content-Encoding") == "gzip" {
				zr, err := gzip.NewReader(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				defer zr.Close()
				reader = zr
			}
			body, err := io.ReadAll(reader)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var streamURL string
			switch {
			case bytes.Contains(body, []byte(ep1ID)):
				streamURL = server.URL + "/ep1.mp4"
			case bytes.Contains(body, []byte(ep2ID)):
				streamURL = server.URL + "/ep2.mp4"
			default:
				http.Error(w, "unknown episode", http.StatusNotFound)
				return
			}
			modelJSON, _ := json.Marshal(map[string]any{
				"status":         10,
				"video_id":       "v-mixed-fixture",
				"media_type":     "video",
				"video_duration": 1.0,
				"url_expire":     1893456000,
				"video_list": []map[string]any{
					{
						"main_url": streamURL,
						"video_meta": map[string]any{
							"definition": "1080p",
							"codec_type": "bytevc1",
							"vwidth":     256,
							"vheight":    256,
							"bitrate":    1000000,
							"size":       100000,
						},
					},
				},
			})
			resp, _ := json.Marshal(map[string]any{
				"code":    0,
				"message": "ok",
				"data": map[string]any{
					"video_model": string(modelJSON),
				},
			})
			_, _ = w.Write(resp)
		case "/ep1.mp4":
			http.ServeFile(w, r, ep1Clip)
		case "/ep2.mp4":
			http.ServeFile(w, r, ep2Clip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ohgWrapper := filepath.Join(t.TempDir(), "ohg")
	writeExecutable(t, ohgWrapper, fmt.Sprintf("#!/usr/bin/env sh\nOHG_TEST_HELPER=1 exec %s \"$@\"\n", shellSingleQuote(exe)))

	workDir := t.TempDir()
	configDir := t.TempDir()
	normalizePath, err := filepath.Abs("../../scripts/normalize-episodes.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", scriptPath, seriesID, "第1季")
	cmd.Dir = workDir
	cmd.Env = envWithOverrides(map[string]string{
		"OHG":                 ohgWrapper,
		"OHG_API_ORIGIN":      server.URL,
		"OHG_REGISTER_ORIGIN": server.URL,
		"OHG_SIGNER_URL":      "",
		"OHG_CONFIG_DIR":      configDir,
		"JOBS":                "2",
		// The real lossless step runs first and declines: the episodes'
		// heights differ by 2 rows and no cropping is allowed.
		"NORMALIZE":      normalizePath,
		"MAX_CROP":       "0",
		"KEEP_ORIGINALS": "1",
	})
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("end-to-end download-series.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	for _, want := range []string{
		"cannot stream-copy",
		"cannot normalize without re-encoding",
		"re-encoding Fixture Mixed Masters/第1季",
		"done in 2 round(s)",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr missing %q:\n%s", want, stderr.String())
		}
	}

	mergedPath := filepath.Join(workDir, seriesTitle, "第1季.mp4")
	if info, err := os.Stat(mergedPath); err != nil || info.Size() == 0 {
		t.Fatalf("merged file %s: %v", mergedPath, err)
	}
	videoDecodeCmd := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-i", mergedPath, "-map", "0:v:0", "-fps_mode", "passthrough", "-f", "framemd5", "-")
	var videoErr bytes.Buffer
	videoDecodeCmd.Stderr = &videoErr
	videoOut, err := videoDecodeCmd.Output()
	if err != nil || len(bytes.TrimSpace(videoErr.Bytes())) != 0 {
		t.Fatalf("decode merged video failed: err=%v, stderr=%s", err, videoErr.String())
	}
	decodedFrames := 0
	for _, line := range strings.Split(strings.TrimSpace(string(videoOut)), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			decodedFrames++
		}
	}
	if decodedFrames != 55 {
		t.Fatalf("decoded %d video frames, want 55 (25 + 30)", decodedFrames)
	}
	audioDecodeCmd := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-i", mergedPath, "-map", "0:a:0", "-ac", "1", "-f", "s16le", "-")
	var audioErr bytes.Buffer
	audioDecodeCmd.Stderr = &audioErr
	audioOut, err := audioDecodeCmd.Output()
	if err != nil || len(bytes.TrimSpace(audioErr.Bytes())) != 0 || len(audioOut) == 0 {
		t.Fatalf("decode merged audio failed: err=%v, pcmBytes=%d, stderr=%s", err, len(audioOut), audioErr.String())
	}
	probeOut, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height,duration", "-of", "csv=p=0", mergedPath).Output()
	if err != nil {
		t.Fatalf("ffprobe merged file: %v", err)
	}
	fields := strings.Split(strings.TrimSpace(string(probeOut)), ",")
	if len(fields) != 3 || fields[0] != "256" || fields[1] != "256" {
		t.Fatalf("unexpected merged video probe %q", strings.TrimSpace(string(probeOut)))
	}
	dur, err := strconv.ParseFloat(fields[2], 64)
	if err != nil || dur < 1.9 || dur > 2.1 {
		t.Fatalf("unexpected merged video duration %q", fields[2])
	}

	episodeDir := filepath.Join(workDir, seriesTitle, "第1季")
	for _, name := range []string{"第001集.mp4", "第002集.mp4"} {
		if _, err := os.Stat(filepath.Join(episodeDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be deleted after verified merge, stat err=%v", name, err)
		}
	}
	for name, wantBytes := range map[string][]byte{
		"第001集.mp4": ep1Bytes,
		"第002集.mp4": ep2Bytes,
	} {
		gotBytes, err := os.ReadFile(filepath.Join(episodeDir, "originals", name))
		if err != nil {
			t.Fatalf("read original %s: %v", name, err)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("original %s bytes differ (got %d, want %d)", name, len(gotBytes), len(wantBytes))
		}
	}

	// By default the originals go with the episodes, leaving only the merge.
	again := exec.Command("bash", scriptPath, seriesID, "第1季")
	again.Dir = t.TempDir()
	for _, kv := range cmd.Env {
		if !strings.HasPrefix(kv, "KEEP_ORIGINALS=") {
			again.Env = append(again.Env, kv)
		}
	}
	if out, err := again.CombinedOutput(); err != nil || !strings.Contains(string(out), "deleted 2 merged original(s)") {
		t.Fatalf("default run: %v\n%s", err, out)
	}
	entries, err := os.ReadDir(filepath.Join(again.Dir, seriesTitle))
	if err != nil || len(entries) != 1 || entries[0].Name() != "第1季.mp4" {
		t.Fatalf("default run left %v, %v; want only the merged file", entries, err)
	}
}

func TestDownloadSeriesRetriesDownloadDurationFailureButStopsOnMergeError(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	scriptPath, err := filepath.Abs("../../scripts/download-series.sh")
	if err != nil {
		t.Fatal(err)
	}
	stubBin := makeStubBinDir(t)
	basePath := stubBin + string(os.PathListSeparator) + os.Getenv("PATH")

	t.Run("retries transient download duration failure across rounds", func(t *testing.T) {
		workDir := t.TempDir()
		stateDir := t.TempDir()
		ohgPath := filepath.Join(stateDir, "stub-ohg")
		countFile := filepath.Join(stateDir, "ohg-count")

		writeExecutable(t, ohgPath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
count=0
[ -f %s ] && count=$(cat %s)
count=$((count + 1))
printf '%%s' "$count" > %s
if [ "$count" -eq 1 ]; then
    echo "ohg: video duration 10s, shorter than catalog duration 59s; retrying the backup URL" >&2
    echo "ohg: episode 16: video duration 10s, shorter than catalog duration 59s" >&2
    echo "ohg: 1 of 339 episodes failed; missing episodes: 16" >&2
    exit 1
fi
printf 'merged\tout/第9季.mp4\t339 episodes\n'
`, shellSingleQuote(countFile), shellSingleQuote(countFile), shellSingleQuote(countFile)))

		cmd := exec.Command("bash", scriptPath, "7704166717769190424", "第9季", "--dir", "out")
		cmd.Dir = workDir
		cmd.Env = envWithOverrides(map[string]string{
			"PATH":        basePath,
			"OHG":         ohgPath,
			"RETRY_DELAY": "1",
		})
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("download-series.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		if got, _ := os.ReadFile(countFile); string(got) != "2" {
			t.Fatalf("ohg count = %q, want 2", got)
		}
		if !strings.Contains(stderr.String(), "done in 2 round(s)") {
			t.Fatalf("stderr missing round 2 completion:\n%s", stderr.String())
		}
	})

	for _, tc := range []struct {
		name       string
		errLine    string
		wantNotice string
	}{
		{
			name:       "stops on disk merge duration error",
			errLine:    "ohg: 第016集.mp4: video duration 57s, shorter than catalog duration 59s",
			wantNotice: "merge step failed on files already on disk",
		},
		{
			name:       "stops on fatal missing bvc2 decoder",
			errLine:    "ohg: episode 16: decrypt failed: codec is not supported by installed ffmpeg: bytevc2 stream requires ffmpeg built with bvc2 decoder",
			wantNotice: "download failed on a local file, codec, or catalog entry that retrying cannot fix",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			stateDir := t.TempDir()
			ohgPath := filepath.Join(stateDir, "stub-ohg")
			countFile := filepath.Join(stateDir, "ohg-count")

			writeExecutable(t, ohgPath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
count=0
[ -f %s ] && count=$(cat %s)
count=$((count + 1))
printf '%%s' "$count" > %s
echo %s >&2
exit 1
`, shellSingleQuote(countFile), shellSingleQuote(countFile), shellSingleQuote(countFile), shellSingleQuote(tc.errLine)))

			cmd := exec.Command("bash", scriptPath, "7704166717769190424", "第9季", "--dir", "out")
			cmd.Dir = workDir
			cmd.Env = envWithOverrides(map[string]string{
				"PATH":         basePath,
				"OHG":          ohgPath,
				"RETRY_DELAY":  "1",
				"MAX_ATTEMPTS": "2",
			})
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err := cmd.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("expected exit 1, got err=%v\nstderr:\n%s", err, stderr.String())
			}
			if got, _ := os.ReadFile(countFile); string(got) != "1" {
				t.Fatalf("ohg count = %q, want 1 (should not retry)", got)
			}
			if !strings.Contains(stderr.String(), tc.wantNotice) {
				t.Fatalf("stderr missing %q:\n%s", tc.wantNotice, stderr.String())
			}
		})
	}
}

func TestDownloadSeriesNewDeviceResetsOnceBeforeTheFirstRound(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	scriptPath, err := filepath.Abs("../../scripts/download-series.sh")
	if err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	stateDir := t.TempDir()
	ohgPath := filepath.Join(stateDir, "stub-ohg")
	logFile := filepath.Join(stateDir, "ohg-calls")

	// Logs every call; the first download round fails as a refused device
	// does, so a second round shows whether the reset is repeated.
	writeExecutable(t, ohgPath, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> %s
[ "$1" = download ] || exit 0
if [ "$(grep -c '^download' %s)" -eq 1 ]; then
    echo "ohg: episode 1: openhongguo: anonymous response was empty" >&2
    echo "ohg: 1 of 1 episodes failed; missing episodes: 1" >&2
    exit 1
fi
printf 'merged\tout/第11季.mp4\t1 episodes\n'
`, shellSingleQuote(logFile), shellSingleQuote(logFile)))

	cmd := exec.Command("bash", scriptPath, "7718447843735784510", "第11季", "--dir", "out", "--new-device")
	cmd.Dir = workDir
	cmd.Env = envWithOverrides(map[string]string{
		"PATH":        makeStubBinDir(t) + string(os.PathListSeparator) + os.Getenv("PATH"),
		"OHG":         ohgPath,
		"RETRY_DELAY": "1",
	})
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("download-series.sh failed: %v\nstderr:\n%s", err, stderr.String())
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(calls) != 3 || calls[0] != "device reset" {
		t.Fatalf("ohg calls:\n%s", raw)
	}
	for _, call := range calls[1:] {
		if !strings.HasPrefix(call, "download ") || strings.Contains(call, "--new-device") {
			t.Fatalf("round got %q; want a download without --new-device\nall calls:\n%s", call, raw)
		}
	}
	if !strings.Contains(stderr.String(), "discarding the anonymous device") {
		t.Fatalf("stderr missing the reset notice:\n%s", stderr.String())
	}
}

func TestDownloadSeriesLowersMusicOfMergedFiles(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	scriptPath, err := filepath.Abs("../../scripts/download-series.sh")
	if err != nil {
		t.Fatal(err)
	}
	basePath := makeStubBinDir(t) + string(os.PathListSeparator) + os.Getenv("PATH")
	const merged = "merged\t-out/第7季_第001-150集.mp4\texists\n" +
		"151\t-out/第7季/第151集.mp4\t1024\n" +
		"merged\t-out/第7季_第151集.mp4\t1 episodes\n"
	const first, second = "./-out/第7季_第001-150集", "./-out/第7季_第151集"
	lowered := func(db, path string) string {
		return "music --music-db " + db + " " + path + ".mp4 " + path + "_音乐减弱.mp4"
	}
	for _, tc := range []struct {
		name     string
		flag     string
		stderr   string
		ohgExit  int
		setup    int
		music    int
		existing string
		exit     int
		want     []string // the calls of ohg and the music script, in order
	}{
		{name: "off by default", want: []string{"ohg"}},
		{name: "default level", flag: "--lower-music", want: []string{"music --setup", "ohg", lowered("20", first), lowered("20", second)}},
		{name: "given level", flag: "--lower-music=12", want: []string{"music --setup", "ohg", lowered("12", first), lowered("12", second)}},
		{name: "lowered copy kept", flag: "--lower-music", existing: first + "_音乐减弱.mp4", want: []string{"music --setup", "ohg", lowered("20", second)}},
		{name: "everything merged before", flag: "--lower-music", stderr: "ohg: x: file already exists", ohgExit: 1, want: []string{"music --setup", "ohg", lowered("20", first), lowered("20", second)}},
		{name: "failed round", flag: "--lower-music", ohgExit: 1, exit: 1, want: []string{"music --setup", "ohg"}},
		{name: "failed setup stops before the download", flag: "--lower-music", setup: 1, exit: 1, want: []string{"music --setup"}},
		{name: "failed lowering", flag: "--lower-music", music: 3, exit: 3, want: []string{"music --setup", "ohg", lowered("20", first)}},
		{name: "bad level", flag: "--lower-music=loud", exit: 2},
		{name: "level out of range", flag: "--lower-music=61", exit: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, stateDir := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(workDir, "-out"), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.existing != "" {
				if err := os.WriteFile(filepath.Join(workDir, tc.existing), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			calls := filepath.Join(stateDir, "calls")
			ohgPath, musicPath := filepath.Join(stateDir, "stub-ohg"), filepath.Join(stateDir, "stub-music")
			writeExecutable(t, ohgPath, fmt.Sprintf(`#!/usr/bin/env bash
case "$*" in *--lower-music*) echo "ohg got --lower-music" >> %[1]s ;; *) echo ohg >> %[1]s ;; esac
printf %%s %[2]s
echo %[3]s >&2
exit %[4]d
`, shellSingleQuote(calls), shellSingleQuote(merged), shellSingleQuote(tc.stderr), tc.ohgExit))
			writeExecutable(t, musicPath, fmt.Sprintf(`#!/usr/bin/env bash
echo "music $*" >> %s
[ "$1" = --setup ] && exit %d
exit %d
`, shellSingleQuote(calls), tc.setup, tc.music))

			args := []string{scriptPath, "7684198070774402110", "第7季", "--dir", "-out"}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			cmd := exec.Command("bash", args...)
			cmd.Dir = workDir
			cmd.Env = envWithOverrides(map[string]string{"PATH": basePath, "OHG": ohgPath, "LOWER_MUSIC": musicPath, "MAX_ATTEMPTS": "1"})
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			_ = cmd.Run()
			if got := cmd.ProcessState.ExitCode(); got != tc.exit {
				t.Fatalf("exit %d, want %d\nstderr:\n%s", got, tc.exit, stderr.String())
			}
			raw, err := os.ReadFile(calls)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if got, want := strings.TrimSpace(string(raw)), strings.Join(tc.want, "\n"); got != want {
				t.Fatalf("calls:\n%s\nwant:\n%s\nstderr:\n%s", got, want, stderr.String())
			}
		})
	}
}

// Runs the real models, so only where scripts/lower-music.sh --setup has run.
func TestLowerMusicKeepsVideoAndLowersMusicGPU(t *testing.T) {
	requireNVENC(t)
	scriptPath, err := filepath.Abs("../../scripts/lower-music.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("../../.tools/lower-music/ready"); err != nil {
		t.Skip("music separation is not set up")
	}
	dir := t.TempDir()
	input, output := filepath.Join(dir, "-剧.mp4"), filepath.Join(dir, "-剧_音乐减弱.mp4")
	// A sustained chord, which the models take for music, and no speech.
	const chord = "0.08*(sin(2*PI*110*t)+sin(2*PI*220*t)+sin(2*PI*277.2*t)+sin(2*PI*329.6*t)+sin(2*PI*440*t)+sin(2*PI*554.4*t)+sin(2*PI*659.3*t))"
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=20",
		"-f", "lavfi", "-i", "aevalsrc='"+chord+"|"+chord+"':s=44100:d=20", "-c:v", "libx264", "-c:a", "aac", input).CombinedOutput(); err != nil {
		t.Fatalf("make input: %v\n%s", err, out)
	}
	run := func() (string, error) {
		cmd := exec.Command(scriptPath, "./-剧.mp4")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run(); err != nil {
		t.Fatalf("lower-music.sh: %v\n%s", err, out)
	}
	volume := func(path string) float64 {
		out, err := exec.Command("ffmpeg", "-hide_banner", "-nostdin", "-i", path, "-vn", "-af", "volumedetect", "-f", "null", "-").CombinedOutput()
		if err != nil {
			t.Fatalf("volumedetect: %v\n%s", err, out)
		}
		_, rest, _ := strings.Cut(string(out), "mean_volume: ")
		db, err := strconv.ParseFloat(strings.Fields(rest)[0], 64)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	if before, after := volume(input), volume(output); before-after < 19 || before-after > 21 {
		t.Fatalf("music at %.1f dB, was %.1f dB; want it 20 dB lower", after, before)
	}
	// The script checks the video itself; a second run must not overwrite.
	if out, err := run(); err == nil || !strings.Contains(out, "file already exists") {
		t.Fatalf("rerun: %v\n%s", err, out)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".ohg-music-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %q", left)
	}
}
