package cliapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
)

// eventProfiles records resets into a log shared with eventService, so a test
// can check that the device is discarded before the command's first request.
type eventProfiles struct {
	events   *[]string
	resetErr error
}

func (p eventProfiles) Load(context.Context) (*sdk.DeviceProfile, error) {
	return nil, sdk.ErrProfileNotFound
}

func (p eventProfiles) Reset(context.Context) error {
	*p.events = append(*p.events, "reset")
	return p.resetErr
}

type eventService struct {
	*captureService
	events *[]string
	query  string
}

func (s *eventService) Discover(ctx context.Context, opts sdk.DiscoverOptions) (*sdk.Page[model.SeriesSummary], error) {
	*s.events = append(*s.events, "discover")
	return s.captureService.Discover(ctx, opts)
}

func (s *eventService) Search(ctx context.Context, query string, opts sdk.SearchOptions) (*sdk.Page[model.SeriesSummary], error) {
	*s.events = append(*s.events, "search")
	s.query = query
	return s.captureService.Search(ctx, query, opts)
}

func TestNewDeviceDiscardsTheDeviceBeforeTheCommand(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		resetErr   error
		wantCode   int
		wantEvents string
		wantQuery  string
	}{
		{name: "before the command", args: []string{"--new-device", "discover", "--json"}, wantCode: ExitOK, wantEvents: "reset discover"},
		{name: "after the command's flags", args: []string{"discover", "--json", "--new-device"}, wantCode: ExitOK, wantEvents: "reset discover"},
		{name: "given twice resets once", args: []string{"discover", "--new-device", "--new-device"}, wantCode: ExitOK, wantEvents: "reset discover"},
		{name: "without the flag", args: []string{"discover", "--json"}, wantCode: ExitOK, wantEvents: "discover"},
		// After "--" it is an operand: here the search keyword.
		{name: "after a double dash", args: []string{"search", "--", "--new-device"}, wantCode: ExitOK, wantEvents: "search", wantQuery: "--new-device"},
		{name: "with a value", args: []string{"discover", "--new-device=1"}, wantCode: ExitUsage, wantEvents: ""},
		{name: "help does not reset", args: []string{"--new-device", "help"}, wantCode: ExitOK, wantEvents: ""},
		// device show would read the profile just deleted; device reset is the same step.
		{name: "device refuses it", args: []string{"device", "show", "--new-device"}, wantCode: ExitUsage, wantEvents: ""},
		{name: "failed reset stops the command", args: []string{"discover", "--new-device"}, resetErr: errors.New("disk full"), wantCode: ExitFailure, wantEvents: "reset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			svc := &eventService{captureService: &captureService{}, events: &events}
			var stderr bytes.Buffer
			code := Run(context.Background(), tc.args, Dependencies{
				Service:  svc,
				Profiles: eventProfiles{events: &events, resetErr: tc.resetErr},
				Stdout:   io.Discard,
				Stderr:   &stderr,
			})
			if code != tc.wantCode {
				t.Fatalf("exit %d, want %d; stderr: %s", code, tc.wantCode, stderr.String())
			}
			if got := strings.Join(events, " "); got != tc.wantEvents {
				t.Fatalf("events %q, want %q", got, tc.wantEvents)
			}
			if svc.query != tc.wantQuery {
				t.Fatalf("search query %q, want %q", svc.query, tc.wantQuery)
			}
			announced := strings.Contains(stderr.String(), "discarded the anonymous device")
			if announced != (tc.resetErr == nil && strings.HasPrefix(tc.wantEvents, "reset")) {
				t.Fatalf("stderr = %q", stderr.String())
			}
		})
	}
}

func TestCommandSkipsNewDevice(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"download", "7100000000000101"}, "download"},
		{[]string{"--new-device", "download", "7100000000000101"}, "download"},
		{[]string{"--new-device"}, ""},
		{[]string{"--new-device=1", "download"}, ""},
		{nil, ""},
	} {
		if got := Command(tc.args); got != tc.want {
			t.Fatalf("Command(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}
