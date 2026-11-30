package daemon

import (
	"context"
	"testing"

	clockv1 "capsulad/gen/go/capsulad/contracts/clock/v1"
	ringv1 "capsulad/gen/go/capsulad/contracts/ring/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestBuiltinMutatorsRejectCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	clock := &builtinClock{running: true}
	ring := &builtinRing{running: true}
	for _, tc := range []struct {
		name string
		request proto.Message
		call func(context.Context, string, string, []byte, func([]byte) error) error
		service string
	}{
		{"StopwatchStart", &clockv1.StopwatchCommandRequest{}, clock.handleCall, clockServiceName},
		{"StartTimer", &clockv1.StartTimerRequest{DurationMs: 1000}, clock.handleCall, clockServiceName},
		{"CancelTimer", &clockv1.CancelTimerRequest{}, clock.handleCall, clockServiceName},
		{"AddAlarm", &clockv1.AddAlarmRequest{Schedule: "0 7 * * *"}, clock.handleCall, clockServiceName},
		{"DeleteAlarm", &clockv1.DeleteAlarmRequest{}, clock.handleCall, clockServiceName},
		{"SetAlarmEnabled", &clockv1.SetAlarmEnabledRequest{}, clock.handleCall, clockServiceName},
		{"DismissAlert", &clockv1.DismissAlertRequest{}, clock.handleCall, clockServiceName},
		{"UpdateSettings", &ringv1.UpdateSettingsRequest{}, ring.handleCall, ringServiceName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := proto.Marshal(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			err = tc.call(ctx, tc.service, tc.name, request, func([]byte) error {
				t.Fatal("cancelled mutator emitted a response")
				return nil
			})
			if status.Code(err) != codes.Canceled {
				t.Fatalf("error = %v, want canceled", err)
			}
		})
	}
}

func TestCancelledBuiltinSettingsWritesDoNotCommit(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		appID string
		write func() error
	}{
		{clockAppID, func() error {
			_, err := d.builtins.clock.addAlarm(ctx, "0 7 * * *", "", "", false, false, 0)
			return err
		}},
		{ringAppID, func() error {
			_, err := d.builtins.ring.updateSettings(ctx, &ringv1.UpdateSettingsRequest{
				Values: &ringv1.RingSettings{Effect: "static"}, UpdateFields: []string{"effect"},
			})
			return err
		}},
	} {
		t.Run(tc.appID, func(t *testing.T) {
			before, err := d.appCfg.Revision(tc.appID)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.write(); status.Code(err) != codes.Canceled {
				t.Fatalf("write error = %v, want canceled", err)
			}
			after, err := d.appCfg.Revision(tc.appID)
			if err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Fatalf("settings revision changed from %d to %d", before, after)
			}
		})
	}
}
