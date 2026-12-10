package rockchip

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"capsulad/internal/backend"
)

// TestLiveIndicator exercises the real AW2013 LED-class channels on a Fat
// Capsula. It is skipped unless CAPSULAD_INDICATOR_LIVE=1, because it writes
// visible hardware. Run the cross-compiled test binary on the device:
//
//	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go test -c -o /tmp/rockchip.test ./internal/backend/rockchip
//	adb push /tmp/rockchip.test /data/local/tmp/
//	adb shell 'CAPSULAD_INDICATOR_LIVE=1 /data/local/tmp/rockchip.test -test.run TestLiveIndicator -test.v'
func TestLiveIndicator(t *testing.T) {
	if os.Getenv("CAPSULAD_INDICATOR_LIVE") != "1" {
		t.Skip("set CAPSULAD_INDICATOR_LIVE=1 to drive the physical indicator")
	}
	ind, err := openChannelIndicator(Config{
		LEDSysfsClassDir:     "/sys/class/leds",
		LEDIndicatorPrefix:   "led",
		LEDIndicatorChannels: [3]int{37, 38, 39},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ind.Close()
	defer func() { _ = ind.WriteIndicator(backend.IndicatorFrame{}) }()

	cases := []struct {
		name  string
		color backend.RGB
	}{
		{"red", backend.RGB{R: 255}},
		{"green", backend.RGB{G: 255}},
		{"blue", backend.RGB{B: 255}},
		{"white", backend.RGB{R: 255, G: 255, B: 255}},
		{"off", backend.RGB{}},
	}
	for _, tc := range cases {
		if err := ind.WriteIndicator(backend.IndicatorFrame{Color: tc.color, Brightness: 1}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for i, channel := range []int{37, 38, 39} {
			raw, err := os.ReadFile(filepath.Join("/sys/class/leds", "led"+strconv.Itoa(channel), "brightness"))
			if err != nil {
				t.Fatalf("%s channel %d: %v", tc.name, channel, err)
			}
			want := []uint8{tc.color.R, tc.color.G, tc.color.B}[i]
			if got := strings.TrimSpace(string(raw)); got != strconv.Itoa(int(want)) {
				t.Fatalf("%s channel %d = %q, want %d", tc.name, channel, got, want)
			}
		}
		t.Logf("%s confirmed by sysfs read-back", tc.name)
		time.Sleep(1500 * time.Millisecond)
	}
}
