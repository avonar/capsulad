#include "textflag.h"

// Fused leaky-relu + clamp floor, four float32 lanes per vector (see act.go
// for the semantics and the bit-exactness argument). Per vector:
//
//	p = v * alpha               FMUL   (the reference's only arithmetic)
//	m = v < 0                   FCMLT #0 (false for NaN and -0)
//	r = m ? p : v               BSL
//	k = floor > r               FCMGT  (false for NaN)
//	r = k ? floor : r           BIT
//
// Only selects decide which bits are stored, so NaN payloads, -0 and the
// reference's rounding all carry over unchanged. The loop is straight-line
// with no data-dependent branch, and works on four vectors (sixteen values)
// per iteration as four independent chains; the next group's load is issued
// before the current group's compare/select tail so an in-order core
// (Cortex-A35) does not stall on load latency. Registers: V0-V7 and V16-V23
// for data, V30 = alpha, V31 = floor. V8-V15 (callee-saved) are not touched.
//
// The Go assembler has no mnemonics for these vector forms, so they are
// WORD-encoded. Each base opcode was checked against clang (Apple clang,
// -arch arm64) by assembling the instruction shown and reading the word back
// with objdump; the register fields are Rd [4:0], Rn [9:5], Rm [20:16]:
//
//	fmul.4s  v4, v0, v30       6e3edc04   FMUL  Vd.4S, Vn.4S, Vm.4S
//	fcmlt.4s v16, v0, #0.0     4ea0e810   FCMLT Vd.4S, Vn.4S, #0.0
//	fcmgt.4s v20, v31, v16     6eb0e7f4   FCMGT Vd.4S, Vn.4S, Vm.4S (Vn > Vm)
//	bsl.16b  v16, v4, v0       6e601c90   BSL   Vd.16B, Vn.16B, Vm.16B
//	bit.16b  v16, v31, v20     6eb41ff0   BIT   Vd.16B, Vn.16B, Vm.16B
//
// go tool objdump of the built package decodes every WORD below back to the
// intended instruction (verified when this file was written).

// Vd = Vn * Vm
#define FMUL4S(d, n, m) WORD $(0x6E20DC00 | ((m)<<16) | ((n)<<5) | (d))
// Vd = (Vn < 0) ? ~0 : 0, per lane
#define FCMLTZ4S(d, n) WORD $(0x4EA0E800 | ((n)<<5) | (d))
// Vd = (Vn > Vm) ? ~0 : 0, per lane
#define FCMGT4S(d, n, m) WORD $(0x6EA0E400 | ((m)<<16) | ((n)<<5) | (d))
// Vd = (Vd & Vn) | (~Vd & Vm): Vd selects Vn where set, Vm elsewhere
#define BSL16B(d, n, m) WORD $(0x6E601C00 | ((m)<<16) | ((n)<<5) | (d))
// Vd = (Vd & ~Vm) | (Vn & Vm): insert Vn where Vm is set
#define BIT16B(d, n, m) WORD $(0x6EA01C00 | ((m)<<16) | ((n)<<5) | (d))

// Leaky-relu select for four vectors: V16..V19 = V0..V3 < 0 ? V0..V3*alpha : V0..V3.
// Afterwards V0..V3 are free.
#define LEAKY4 \
	FMUL4S(4, 0, 30); FMUL4S(5, 1, 30); FMUL4S(6, 2, 30); FMUL4S(7, 3, 30); \
	FCMLTZ4S(16, 0); FCMLTZ4S(17, 1); FCMLTZ4S(18, 2); FCMLTZ4S(19, 3); \
	BSL16B(16, 4, 0); BSL16B(17, 5, 1); BSL16B(18, 6, 2); BSL16B(19, 7, 3)

// Clamp floor for four vectors in V16..V19.
#define CLAMP4 \
	FCMGT4S(20, 31, 16); FCMGT4S(21, 31, 17); FCMGT4S(22, 31, 18); FCMGT4S(23, 31, 19); \
	BIT16B(16, 31, 20); BIT16B(17, 31, 21); BIT16B(18, 31, 22); BIT16B(19, 31, 23)

// func leakyClampNEON(data []float32, alpha, floor float32)
//
// len(data) must be a multiple of four; the Go wrapper passes the rest to
// leakyClampGo.
TEXT ·leakyClampNEON(SB), NOSPLIT, $0-32
	MOVD	data_base+0(FP), R0	// load pointer
	MOVD	data_len+8(FP), R1
	MOVWU	alpha+24(FP), R4
	MOVWU	floor+28(FP), R5
	VMOV	R4, V30.S[0]
	VDUP	V30.S[0], V30.S4
	VMOV	R5, V31.S[0]
	VDUP	V31.S[0], V31.S4
	MOVD	R0, R3			// store pointer

	LSR	$4, R1, R2		// groups of sixteen values
	CBZ	R2, tail
	VLD1.P	64(R0), [V0.S4, V1.S4, V2.S4, V3.S4]
	SUBS	$1, R2
	BEQ	lastGroup
group:
	LEAKY4
	VLD1.P	64(R0), [V0.S4, V1.S4, V2.S4, V3.S4]	// next group, ahead of use
	CLAMP4
	VST1.P	[V16.S4, V17.S4, V18.S4, V19.S4], 64(R3)
	SUBS	$1, R2
	BNE	group
lastGroup:
	LEAKY4
	CLAMP4
	VST1.P	[V16.S4, V17.S4, V18.S4, V19.S4], 64(R3)

tail:
	AND	$15, R1, R2
	LSR	$2, R2			// remaining whole vectors (0-3)
	CBZ	R2, done
tailLoop:
	VLD1	(R3), [V0.S4]
	FMUL4S(4, 0, 30)
	FCMLTZ4S(16, 0)
	BSL16B(16, 4, 0)
	FCMGT4S(20, 31, 16)
	BIT16B(16, 31, 20)
	VST1.P	[V16.S4], 16(R3)
	SUBS	$1, R2
	BNE	tailLoop
done:
	RET
