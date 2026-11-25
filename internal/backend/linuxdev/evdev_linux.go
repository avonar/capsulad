//go:build linux

package linuxdev

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"capsulad/internal/backend"
)

const (
	evSyn = 0
	evKey = 1
	evAbs = 3
	evSw  = 5

	synReport   = 0
	synDropped  = 3

	absX          = 0x00
	absY          = 0x01
	absPressure   = 0x18
	absMTSlot     = 0x2f
	absMTTouchMajor = 0x30
	absMTPosX     = 0x35
	absMTPosY     = 0x36
	absMTTracking = 0x39
	absMTPressure = 0x3a

	btnTouch     = 0x14a
	swMicInsert  = 0x0004

	// eviocsetClockID is EVIOCSCLOCKID: _IOW('E', 0xa0, int). It selects the
	// clock an evdev device stamps its events with.
	eviocsetClockID = 0x400445a0

	// maxEventAge bounds how old a kernel timestamp may be before it is treated
	// as unusable. Beyond it the event cannot contribute to a gesture or a hold
	// anyway, and read time is the safer fallback.
	maxEventAge = 5 * time.Second
)

type evdevTouch struct {
	devices []*evdevDevice
	mu      sync.Mutex
	closed  bool
	fds     []int
}

type mtSlotState struct {
	tracking int
	x, y     float32
	pressure float32
	hasPres  bool
	touching bool
	release  bool
}

type evdevDevice struct {
	path        string
	fd          int
	keys        KeyMap
	x, y        axis
	hasAbs      bool
	hasPressure bool
	rotateTouch bool
	singleX     float32
	singleY     float32
	hasSwitch   bool
	touching    bool
	pressure    float32
	slot        int
	dropped     bool
	hasMT       bool
	maxSlots    int
	slots       []mtSlotState
	switchState int
	switchKnown bool
	// switchReader overrides the ioctl in tests.
	switchReader func(int, int) (int, bool)
	// monotonic is true when the device accepted EVIOCSCLOCKID(CLOCK_MONOTONIC)
	// and therefore stamps kernel events on the monotonic clock. Otherwise the
	// default CLOCK_REALTIME timestamps are used.
	monotonic bool
}

type axis struct {
	min, max int32
}

func (a axis) norm(v int32) float32 {
	if a.max <= a.min {
		return 0
	}
	f := float32(v-a.min) / float32(a.max-a.min)
	if f < 0 {
		f = 0
	}
	if f > 1 {
		f = 1
	}
	return f
}

func (t *evdevTouch) Caps() backend.TouchCaps {
	caps := backend.TouchCaps{
		PartialGestures:  true,
		SemanticGestures: []string{"tap", "double_tap", "hold", "swipe_left", "swipe_right", "swipe_up", "swipe_down", "circle_cw", "circle_ccw", "primary"},
	}
	for _, d := range t.devices {
		// A key-only panel has no coordinate surface, so full capture can still
		// receive every key and inferred gesture while raw coordinates remain
		// unavailable.
		if len(d.keys) > 0 {
			caps.FullPanel = true
		}
		if d.hasAbs {
			caps.Coordinates = true
			caps.FullRaw = true
		}
		if d.hasPressure {
			caps.Pressure = true
		}
	}
	if len(t.devices) > 0 {
		caps.FullPanel = true
	}
	return caps
}

// ProbeEvdev opens every evdev node under eventDir whose name starts with
// eventPrefix and returns the combined panel, or nil when there is none.
// rootPrefix roots the paths against an extracted firmware tree.
func ProbeEvdev(rootPrefix, eventDir, eventPrefix string, keys KeyMap) backend.TouchDevice {
	return ProbeEvdevWithRotation(rootPrefix, eventDir, eventPrefix, keys, false)
}

// ProbeEvdevWithRotation optionally maps normalized coordinates to the panel's
// physical orientation (x = raw y, y = 1 - raw x).
func ProbeEvdevWithRotation(rootPrefix, eventDir, eventPrefix string, keys KeyMap, rotateTouch bool) backend.TouchDevice {
	dir := filepath.Join(rootPrefix, eventDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), eventPrefix) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	t := &evdevTouch{}
	for _, name := range names {
		dev, err := openEvdev(filepath.Join(dir, name), keys)
		if err != nil {
			continue
		}
		dev.rotateTouch = rotateTouch
		t.devices = append(t.devices, dev)
	}
	if len(t.devices) == 0 {
		return nil
	}
	return t
}


func readSwitchState(fd, code int) (int, bool) {
	buf := make([]byte, 8)
	req := eviocgsw(len(buf))
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return 0, false
	}
	idx := code / 64
	if idx >= len(buf)/8 {
		return 0, false
	}
	word := binary.LittleEndian.Uint64(buf)
	if code >= 64 {
		// only first word supported for this switch
	}
	if word&(1<<uint(code%64)) != 0 {
		return 1, true
	}
	return 0, true
}

func eviocgsw(size int) uintptr {
	const iocRead = 2
	return uintptr(iocRead<<30 | size<<16 | int('E')<<8 | 0x1b)
}

// emitSwitchState samples the kernel's current latched state rather than a
// queued edge: an old unmute event must not override a newer physical mute.
// A failed read is explicitly unknown, which keeps microphone admission closed.
func (d *evdevDevice) emitSwitchState(emit func(backend.InputEvent)) {
	reader := d.switchReader
	if reader == nil {
		reader = readSwitchState
	}
	v, ok := reader(d.fd, swMicInsert)
	d.switchState, d.switchKnown = v, ok
	if !ok {
		v = -1
	}
	emit(backend.InputEvent{Switch: &backend.SwitchEvent{Code: swMicInsert, Value: v}})
}

func openEvdev(path string, keys KeyMap) (*evdevDevice, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	dev := &evdevDevice{path: path, fd: fd, keys: keys, monotonic: setEventClock(fd)}
	if bitSet(fd, evSw, swMicInsert) {
		dev.hasSwitch = true
	}
	if bitSet(fd, evAbs, absX) || bitSet(fd, evAbs, absMTPosX) {
		dev.hasAbs = true
		dev.x = absAxis(fd, absMTPosX)
		dev.y = absAxis(fd, absMTPosY)
		if dev.x.max == 0 {
			dev.x = absAxis(fd, absX)
			dev.y = absAxis(fd, absY)
		}
	}
	if bitSet(fd, evAbs, absMTSlot) {
		info := absAxis(fd, absMTSlot)
		dev.hasMT = true
		dev.maxSlots = int(info.max) + 1
		if dev.maxSlots < 1 {
			dev.maxSlots = 1
		}
		if dev.maxSlots > 16 {
			dev.maxSlots = 16
		}
		dev.slots = make([]mtSlotState, dev.maxSlots)
		for i := range dev.slots {
			dev.slots[i].tracking = -1
		}
	}
	dev.hasPressure = bitSet(fd, evAbs, absPressure) || bitSet(fd, evAbs, absMTPressure)
	return dev, nil
}

func bitSet(fd int, evType, code int) bool {
	buf := make([]byte, 8)
	req := eviocgbit(evType, len(buf))
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return false
	}
	idx := code / 8
	if idx >= len(buf) {
		return false
	}
	return buf[idx]&(1<<uint(code%8)) != 0
}

func eviocgbit(ev, size int) uintptr {
	const iocRead = 2
	return uintptr(iocRead<<30 | size<<16 | int('E')<<8 | (0x20 + ev))
}

type absInfoRaw struct {
	Value, Min, Max, Fuzz, Flat, Resolution int32
}

func absAxis(fd int, code int) axis {
	var info absInfoRaw
	req := uintptr(2<<30 | int(unsafe.Sizeof(info))<<16 | int('E')<<8 | (0x40 + code))
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(&info)))
	if errno != 0 {
		return axis{}
	}
	return axis{min: info.Min, max: info.Max}
}

func (t *evdevTouch) Start(ctx context.Context, emit func(backend.InputEvent)) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return backend.ErrUnavailable
	}
	for _, d := range t.devices {
		_ = unix.SetNonblock(d.fd, false)
		t.fds = append(t.fds, d.fd)
	}
	t.mu.Unlock()
	var wg sync.WaitGroup
	for _, d := range t.devices {
		wg.Add(1)
		go func(d *evdevDevice) {
			defer wg.Done()
			t.readLoop(ctx, d, emit)
		}(d)
	}
	<-ctx.Done()
	t.Close()
	wg.Wait()
	return nil
}

func (t *evdevTouch) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	for _, d := range t.devices {
		d.dropped = false
		if d.hasMT {
			for i := range d.slots {
				d.slots[i] = mtSlotState{tracking: -1}
			}
		}
	}
	fds := t.fds
	t.fds = nil
	t.mu.Unlock()
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
	return nil
}

// setEventClock asks the device for CLOCK_MONOTONIC event timestamps. The
// default input_event timeval is CLOCK_REALTIME, which can jump and does not
// share an origin with the framework clock; monotonic timestamps let the
// framework recover the real age of an event it read late. The ioctl is
// per-file-descriptor and sets only the timestamp source.
func setEventClock(fd int) bool {
	clockID := int32(unix.CLOCK_MONOTONIC)
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), eviocsetClockID, uintptr(unsafe.Pointer(&clockID)))
	return errno == 0
}

// eventAgeNS converts one kernel timestamp into an age on the same clock. Zero
// means the timestamp cannot be trusted (driver zeroed it, clock mismatch, or
// implausible skew) and the reader must keep its own read time.
func (d *evdevDevice) eventAgeNS(sec, usec int64) uint64 {
	clockID := int32(unix.CLOCK_REALTIME)
	if d.monotonic {
		clockID = int32(unix.CLOCK_MONOTONIC)
	}
	var now unix.Timespec
	if err := unix.ClockGettime(clockID, &now); err != nil {
		return 0
	}
	age := now.Nano() - (sec*1e9 + usec*1e3)
	if age <= 0 || age > int64(maxEventAge) {
		return 0
	}
	return uint64(age)
}

// evdevFrame is one decoded input_event, including the kernel timestamp's age.
type evdevFrame struct {
	typ   uint16
	code  uint16
	value int32
	ageNS uint64
}

func (d *evdevDevice) decode(buf []byte, size int) evdevFrame {
	var sec, usec int64
	if size >= 24 {
		sec = int64(binary.LittleEndian.Uint64(buf[0:8]))
		usec = int64(binary.LittleEndian.Uint64(buf[8:16]))
	} else {
		sec = int64(int32(binary.LittleEndian.Uint32(buf[0:4])))
		usec = int64(int32(binary.LittleEndian.Uint32(buf[4:8])))
	}
	// input_event is timeval + type(u16) + code(u16) + value(s32); the tail is
	// identical for 32- and 64-bit time_t, only its offset differs.
	off := size - 8
	return evdevFrame{
		typ:   binary.LittleEndian.Uint16(buf[off : off+2]),
		code:  binary.LittleEndian.Uint16(buf[off+2 : off+4]),
		value: int32(binary.LittleEndian.Uint32(buf[off+4 : off+8])),
		ageNS: d.eventAgeNS(sec, usec),
	}
}

func (t *evdevTouch) readLoop(ctx context.Context, d *evdevDevice, emit func(backend.InputEvent)) {
	size := 24
	if unsafe.Sizeof(uintptr(0)) == 4 {
		size = 16
	}
	buf := make([]byte, size)
	// Re-read at startup; the state captured when the fd was opened can be
	// obsolete by the time the input loop starts.
	if d.hasSwitch {
		d.emitSwitchState(emit)
	}
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		n, err := unix.Read(d.fd, buf)
	if err != nil {
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if d.hasSwitch {
			d.switchKnown = false
			emit(backend.InputEvent{Switch: &backend.SwitchEvent{Code: swMicInsert, Value: -1}})
		}
		return
	}
		if n < size {
			continue
		}
		frame := d.decode(buf, size)
		d.handleFrame(frame, emit)
	}
}

// orientContacts transforms only emitted samples, leaving retained evdev state
// in raw axes so later releases and cancellations are transformed exactly once.
func (d *evdevDevice) orientContacts(contacts []backend.Contact) {
	if d.rotateTouch {
		for i := range contacts {
			contacts[i].X, contacts[i].Y = contacts[i].Y, 1-contacts[i].X
		}
	}
}

func (d *evdevDevice) handleFrame(frame evdevFrame, emit func(backend.InputEvent)) {
	if d.dropped && !(frame.typ == evSyn && frame.code == synReport) {
		return
	}
	switch frame.typ {
	case evKey:
		if int(frame.code) == btnTouch {
			d.touching = frame.value != 0
			return
		}
		if name, ok := d.keys[int(frame.code)]; ok {
			emit(backend.InputEvent{
				EventAgeNS: frame.ageNS,
				Key:        &backend.KeyEvent{Key: name, Pressed: frame.value != 0},
			})
		}
	case evSw:
		if int(frame.code) == swMicInsert {
			d.emitSwitchState(emit)
		}
	case evAbs:
		switch int(frame.code) {
		case absMTSlot:
			d.slot = int(frame.value)
			if d.slot < 0 || d.slot >= d.maxSlots {
				d.slot = 0
			}
		case absX, absMTPosX:
			if d.hasAbs {
				v := d.x.norm(frame.value)
				if d.hasMT && d.slot >= 0 && d.slot < d.maxSlots {
					d.slots[d.slot].x = v
				} else if !d.hasMT {
					d.singleX = v
				}
			}
		case absY, absMTPosY:
			if d.hasAbs {
				v := d.y.norm(frame.value)
				if d.hasMT && d.slot >= 0 && d.slot < d.maxSlots {
					d.slots[d.slot].y = v
				} else if !d.hasMT {
					d.singleY = v
				}
			}
		case absPressure, absMTPressure:
			p := float32(frame.value)
			d.pressure = p
			if d.hasMT && d.slot >= 0 && d.slot < d.maxSlots {
				d.slots[d.slot].pressure = p
				d.slots[d.slot].hasPres = true
			}
		case absMTTracking:
			if !d.hasMT || d.slot < 0 || d.slot >= d.maxSlots {
				break
			}
			if frame.value >= 0 {
				d.slots[d.slot] = mtSlotState{tracking: int(frame.value), touching: true, x: d.slots[d.slot].x, y: d.slots[d.slot].y, pressure: d.slots[d.slot].pressure, hasPres: d.slots[d.slot].hasPres}
			} else {
				st := d.slots[d.slot]
				st.tracking = -1
				st.release = true
				st.touching = false
				d.slots[d.slot] = st
			}
		}
	case evSyn:
		if frame.code == synDropped {
			// Emit explicit contact ends before dropping to avoid orphan presses.
			if d.hasAbs {
				var contacts []backend.Contact
				if d.hasMT {
					for slot := range d.slots {
						st := d.slots[slot]
						if st.tracking < 0 && !st.release && !st.touching {
							continue
						}
						if !st.touching && !st.release && st.tracking < 0 {
							continue
						}
						c := backend.Contact{ID: uint32(slot), X: st.x, Y: st.y, Touching: false}
						if st.hasPres {
							p := st.pressure
							c.Pressure = &p
						}
						contacts = append(contacts, c)
					}
				} else if d.touching {
					var pressure *float32
					if d.hasPressure {
						p := d.pressure
						pressure = &p
					}
					contacts = []backend.Contact{{ID: 0, X: d.singleX, Y: d.singleY, Pressure: pressure, Touching: false}}
				}
				if len(contacts) > 0 {
					d.orientContacts(contacts)
					emit(backend.InputEvent{EventAgeNS: frame.ageNS, Report: &backend.RawReport{Contacts: contacts, CoordinatesValid: true, SampleFormat: "evdev.contact.v1"}, ContactsCancelled: true})
				} else {
					emit(backend.InputEvent{EventAgeNS: frame.ageNS, ContactsCancelled: true})
				}
			}
			d.dropped = true
			d.slot = 0
			if d.hasMT {
				for i := range d.slots {
					d.slots[i].tracking = -1
					d.slots[i].release = false
					d.slots[i].touching = false
				}
			} else {
				d.touching = false
			}
			if d.hasSwitch {
				d.switchKnown = false
				emit(backend.InputEvent{Switch: &backend.SwitchEvent{Code: swMicInsert, Value: -1}})
			}
			return
		}
		if d.dropped {
			if frame.code != synReport {
				return
			}
			if d.hasSwitch {
				d.emitSwitchState(emit)
			}
			d.dropped = false
			return
		}
		if frame.code != synReport || !d.hasAbs {
			return
		}
		// non-MT uses retained coordinates
		var contacts []backend.Contact
		if d.hasMT {
			for slot := range d.slots {
				st := d.slots[slot]
				if st.tracking < 0 && !st.release {
					continue
				}
				touching := st.touching
				if st.release {
					touching = false
				}
				c := backend.Contact{ID: uint32(slot), X: st.x, Y: st.y, Touching: touching}
				if st.hasPres {
					p := st.pressure
					c.Pressure = &p
				}
				contacts = append(contacts, c)
				if st.release {
					d.slots[slot] = mtSlotState{tracking: -1}
				}
			}
			if len(contacts) == 0 {
				return
			}
		} else {
			var pressure *float32
			if d.hasPressure {
				p := d.pressure
				pressure = &p
			}
			contacts = []backend.Contact{{ID: 0, X: d.singleX, Y: d.singleY, Pressure: pressure, Touching: d.touching}}
		}
		d.orientContacts(contacts)
		report := &backend.RawReport{Contacts: contacts, CoordinatesValid: true, SampleFormat: "evdev.contact.v1"}
		emit(backend.InputEvent{EventAgeNS: frame.ageNS, Report: report})
		return
}
}
