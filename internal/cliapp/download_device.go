package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
)

// defaultDeviceResets is how many anonymous devices one download may
// register when playback stops answering for the current one. At about 150
// episodes a device it covers a few thousand episodes; it is only a
// backstop, as deviceRotation itself stops once a new device gets nowhere.
const defaultDeviceResets = 20

// deviceResetter is the part of the SDK client that discards the anonymous
// device and registers a new one (sdk.Client.ResetDevice).
type deviceResetter interface {
	ResetDevice(context.Context) error
}

// deviceRotation replaces the anonymous device while a download runs.
//
// Playback stops resolving episodes for a device once it has resolved a
// batch of them: on 2026-12-18 one device answered empty after 125 episodes
// and the next after 189 (three workers, about a minute each), the cut-off
// device still answered empty six minutes later, and a new device resolved
// episodes again at once. Waiting or retrying with the same device does not
// recover, so the download registers a new one and retries the episode.
//
// The SDK's own per-call device reset stays off for downloads (cmd/ohg),
// because it cannot tell this from an outage: during one, every episode
// would register devices. Here a device this rotation registered that has
// not yet resolved an episode is never replaced: a new device answering
// empty means playback is down for every device (an outage, or the network
// is refused), so further devices would not help. The waiting in
// downloadEpisodes then takes over. A device the run starts with that was
// already on disk is replaced even before it resolves anything, since an
// earlier run may have used it up.
//
// Workers share one rotation. A failure on a device that another worker has
// already replaced retries on the new device instead of replacing it again.
// A nil rotation never replaces the device.
type deviceRotation struct {
	reset func(context.Context) error
	// device is held shared by each resolve and exclusively by a
	// replacement, which so waits for resolves in flight on the old device
	// and holds back new ones until the new device is registered. A resolve
	// thus runs on one device, and its result counts for that device.
	device sync.RWMutex
	// mu guards the fields below.
	mu sync.Mutex
	// gen counts replacements; a worker records it before resolving.
	gen int
	// resolved counts the episodes the current device has resolved.
	resolved int
	// registered marks a device registered during this run: a replacement,
	// or the one the run registers because no device was on disk.
	registered bool
	// left is how many more devices may be registered.
	left int
	// noted is gen+1 once why the device is kept has been reported for gen.
	noted int
}

// newDeviceRotation returns nil when svc cannot replace its device or limit
// is zero. A missing profile means the run's first request registers a new
// device, which then counts as registered by this run.
func newDeviceRotation(ctx context.Context, d Dependencies, limit int) *deviceRotation {
	resetter, ok := d.Service.(deviceResetter)
	if !ok || limit <= 0 {
		return nil
	}
	r := &deviceRotation{reset: resetter.ResetDevice, left: limit}
	if d.Profiles != nil {
		if _, err := d.Profiles.Load(ctx); errors.Is(err, sdk.ErrProfileNotFound) {
			r.registered = true
		}
	}
	return r
}

func (r *deviceRotation) generation() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gen
}

// succeeded records that the current device resolved an episode.
func (r *deviceRotation) succeeded() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolved++
}

// replace registers a new device after the device of generation gen failed
// with cause, and reports whether resolving again can help: true when this
// call or another worker replaced the device since gen.
func (r *deviceRotation) replace(ctx context.Context, gen int, stderr io.Writer, number int, cause error) bool {
	if ctx.Err() != nil {
		return false
	}
	r.device.Lock()
	defer r.device.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen {
		return true
	}
	if r.registered && r.resolved == 0 {
		r.note(stderr, "a new anonymous device got no episode resolved, so playback looks down for every device; keeping it")
		return false
	}
	if r.left == 0 {
		r.note(stderr, "playback stopped answering the anonymous device, and --device-resets allows no more devices")
		return false
	}
	err := r.reset(ctx)
	if ctx.Err() != nil {
		return false
	}
	resolved := r.resolved
	r.left--
	// The store was cleared even if registering failed, so the next request
	// registers a device lazily: count it as a new, unproven device too.
	r.gen++
	r.resolved = 0
	r.registered = true
	if err != nil {
		fmt.Fprintf(stderr, "ohg: episode %d: %v; registering a new anonymous device failed: %v\n", number, cause, err)
		return false
	}
	fmt.Fprintf(stderr, "ohg: episode %d: playback stopped answering the anonymous device after %d episodes this run; registered a new one (%d more allowed)\n",
		number, resolved, r.left)
	return true
}

// note reports once per device why it is kept. The caller holds r.mu.
func (r *deviceRotation) note(stderr io.Writer, why string) {
	if r.noted != r.gen+1 {
		r.noted = r.gen + 1
		fmt.Fprintln(stderr, "ohg:", why)
	}
}

// refusedDevice reports whether err means the service refused the device
// rather than the episode: an empty playback answer or an explicit rejection.
func refusedDevice(err error) bool {
	return errors.Is(err, sdk.ErrAnonymousLimited) || errors.Is(err, sdk.ErrDeviceRejected)
}

// resolvePlayback resolves an episode, replacing the device while that helps.
func (r *deviceRotation) resolvePlayback(ctx context.Context, d Dependencies, episode model.Episode) (*model.Playback, error) {
	if r == nil {
		return d.Service.ResolvePlayback(ctx, episode.ID, sdk.PlaybackOptions{})
	}
	for {
		r.device.RLock()
		gen := r.generation()
		pb, err := d.Service.ResolvePlayback(ctx, episode.ID, sdk.PlaybackOptions{})
		// A protected model comes with ErrDRMProtected: the device works.
		ok := err == nil || pb != nil
		if ok {
			r.succeeded()
		}
		r.device.RUnlock()
		if ok || !refusedDevice(err) || !r.replace(ctx, gen, d.Stderr, episode.Number, err) {
			return pb, err
		}
	}
}
