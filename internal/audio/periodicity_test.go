package audio

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"runtime"
	"testing"
)

// framePeriodicityReference is the direct triple-accumulator form the
// suppressor used before the shared-energy evaluation. It is kept verbatim as
// the equivalence oracle.
func framePeriodicityReference(frame *[captureDSPFrame]float64) float64 {
	var energy float64
	for _, v := range frame {
		energy += v * v
	}
	if energy <= 1e-12 {
		return 0
	}
	best := 0.0
	for lag := 40; lag <= 160; lag++ {
		var num, ea, eb float64
		for i := 0; i+lag < captureDSPFrame; i++ {
			a, b := frame[i], frame[i+lag]
			num += a * b
			ea += a * a
			eb += b * b
		}
		den := math.Sqrt(ea * eb)
		if den > 0 {
			if r := num / den; r > best {
				best = r
			}
		}
	}
	return best
}

// periodicityBattery is the synthetic input set used to prove the cheaper
// periodicity evaluation changes no suppressor decision: tones, mains hum with
// noise, voiced speech-like harmonics, music-like mixes, silence, broadband and
// colored noise, and level sweeps, plus a scene that moves between them.
func periodicityBattery() map[string][]float64 {
	const rate = 16000
	n := 3 * rate
	add := func(dst []float64, src []float64, gain float64) {
		for i := range dst {
			dst[i] += gain * src[i]
		}
	}
	out := map[string][]float64{}
	out["silence"] = make([]float64, n)
	out["tone440"] = sine(rate, 0.2, 440, n)
	out["tone1k_quiet"] = sine(rate, 0.002, 1000, n)
	for _, hz := range []float64{50, 60, 150} {
		s := sine(rate, 0.05, hz, n)
		add(s, uniformNoise(0.02, n, uint64(hz)), 1)
		out["hum_noise_"+itoa(int(hz))] = s
	}
	hum := sine(rate, 0.03, 100, n)
	add(hum, sine(rate, 0.015, 200, n), 1)
	add(hum, sine(rate, 0.01, 300, n), 1)
	add(hum, coloredRoomNoise(n, 11), 0.5)
	out["harmonic_hum_room"] = hum
	tn := sine(rate, 0.1, 440, n)
	add(tn, uniformNoise(0.02, n, 5), 1)
	out["tone_noise"] = tn
	out["white"] = uniformNoise(0.02, n, 9)
	out["room"] = coloredRoomNoise(n, 3)
	out["speech"] = speechLikePCM(rate, 3)
	sp := speechLikePCM(rate, 3)
	add(sp, coloredRoomNoise(n, 4), 0.5)
	out["speech_on_room"] = sp
	// Music-like: a chord with vibrato and a beat envelope plus a noise bed.
	music := make([]float64, n)
	for i := range music {
		t := float64(i) / rate
		env := 0.6 + 0.4*math.Sin(2*math.Pi*2*t)
		vib := 3 * math.Sin(2*math.Pi*5*t)
		music[i] = env * (0.05*math.Sin(2*math.Pi*(220+vib)*t) +
			0.04*math.Sin(2*math.Pi*277.2*t) + 0.03*math.Sin(2*math.Pi*329.6*t) +
			0.02*math.Sin(2*math.Pi*880*t))
	}
	add(music, uniformNoise(0.01, n, 13), 1)
	out["music"] = music
	// Level sweeps: noise and hum ramping across 70 dB.
	sweep := uniformNoise(1, n, 17)
	humSweep := sine(rate, 1, 150, n)
	add(humSweep, uniformNoise(0.3, n, 19), 1)
	for i := range sweep {
		g := math.Pow(10, (-80+70*float64(i)/float64(n))/20)
		sweep[i] *= g
		humSweep[i] *= g
	}
	out["noise_sweep"] = sweep
	out["hum_sweep"] = humSweep
	// Scene: room, then speech, then hum, then room again.
	scene := make([]float64, 0, 4*n)
	scene = append(scene, coloredRoomNoise(n, 21)...)
	scene = append(scene, speechLikePCM(rate, 3)...)
	scene = append(scene, out["hum_noise_150"]...)
	scene = append(scene, coloredRoomNoise(n, 23)...)
	out["scene"] = scene
	return out
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// periodicityGolden is the SHA-256 of the processed S16 output followed by the
// per-hop tracking state for each battery input, produced by the direct-form
// suppressor at commit 6b7dc49. Identical digests prove the cheaper evaluation
// changed neither a state transition nor an output sample.
// The digest depends on floating-point contraction, so it is pinned for
// arm64 (the device and this host); other architectures skip the comparison
// and rely on TestPeriodicityMatchesDirectForm.
var periodicityGolden = map[string]string{
	"silence":           "ff3465f18dcac7c5075ee2754cf90e49b417c32111b037ebdeab6bbe211770df",
	"tone440":           "3fccdf6f6386fc502d01ff469e82728179d6e61c7bd04ad619d1178e7e7c62ad",
	"tone1k_quiet":      "f53992cc3019d26661adee6bd9b54a04e17f3b997811e8567af4c7125598337a",
	"hum_noise_50":      "4e12e9535b7d21ffb78aa3b1f538e606f7654c6618bebfdc81870db4b3c7b51e",
	"hum_noise_60":      "87935c4b323f81258b0077298054303a440aeac1969434c8181b1b0a9494089d",
	"hum_noise_150":     "70d2340acace6347accda80ce97838b24b0e3001d8c9aee1d4b51697cd8b6139",
	"harmonic_hum_room": "813f0e2cbc025e88377ed5ef03be0300927b0cb05383938f1bed381ab3d11aa9",
	"tone_noise":        "3852824fcb41af135ac335a84ecd91f82098fd173cd51dc591faea3e29d0d5cf",
	"white":             "8afb93300e6e4a0f0ae126536c52f76d9c20d74a8ba1bef0a59495295b37847c",
	"room":              "6b3cc7ecca15740f346cc5bf3986b216a2e0e881d3b0888fa3fe6ba3ea371473",
	"speech":            "0cb10d3be8b52b702b9222e3dbe9e68b1576b135d6e89e7857521d8e89d6e6c4",
	"speech_on_room":    "729b543f07857c617a2b30fbe7d96d7937b479670ee88c1c26c7c20ae87fe53c",
	"music":             "ff9ea875bea3637cae009b8b78e3aecfb95f36da1e25cc4268ebe8e843f4f7a4",
	"noise_sweep":       "b4eb1b7e4dd60cdea19e0b55a471e353b7f1053feba27b8cc7a081a44526e4c8",
	"hum_sweep":         "430afd6bc0d23124b4dccd42a24b5607ad27b997939c505b4d50c295bdb21b5b",
	"scene":             "1326e0c99c0296d882a23e0bf51559af91920933f7c2c9f1d2d6ef8682999c3b",
}

func TestSuppressorOutputMatchesDirectFormGolden(t *testing.T) {
	if runtime.GOARCH != "arm64" {
		t.Skip("golden digests are pinned for arm64 floating-point contraction")
	}
	for name, signal := range periodicityBattery() {
		proc := newCaptureProcessor(dspTestFormat(), CaptureDSPOptions{})
		h := sha256.New()
		var b [2]byte
		transitions := 0
		last := false
		for i, x := range signal {
			y := proc.step(x)
			binary.LittleEndian.PutUint16(b[:], uint16(int16(math.Round(y*32767))))
			h.Write(b[:])
			if (i+1)%captureDSPHop == 0 {
				state := byte(0)
				if proc.ns.tracking {
					state = 1
				}
				if proc.ns.tracking != last {
					transitions++
					last = proc.ns.tracking
				}
				h.Write([]byte{state})
			}
		}
		got := hex.EncodeToString(h.Sum(nil))
		want, ok := periodicityGolden[name]
		if !ok {
			t.Errorf("no golden for %s: %q (tracking=%v transitions=%d)", name, got, last, transitions)
			continue
		}
		if got != want {
			t.Errorf("%s: output/state digest %s, direct-form golden %s", name, got, want)
		}
		t.Logf("%s: tracking=%v transitions=%d", name, last, transitions)
	}
}
