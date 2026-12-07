#include "textflag.h"

// Packed convolution kernel, vectorised across output channels (see conv.go
// for the layout and the accumulation-order argument).
//
// One call computes every full block of convBlock=8 output channels for one
// output position. Within a block the bin axis is tiled 4, 2 or 1 bins wide.
// A tile keeps one accumulator register per (bin, four channels): 8, 4 or 2
// independent FMLA chains. A layer exactly two bins wide (the deepest layers)
// instead runs two blocks at a time, so it also has 8 chains. For each (input channel, tap) it loads the tile's
// input bins as one vector, the block's 8 weights as two vectors (sequential,
// post-incremented), and issues one by-element FMLA per accumulator:
//
//	acc[x][q] += w[ic][tap][4q:4q+4] * in(ic, tap, x)
//
// Every accumulator therefore sees bias, then (ic, tap 0, 1, 2) in order, with
// fused multiply-add — the arithmetic of the original NEON kernels.
//
// The loads for the next tap are issued a full tap of FMLAs ahead of their
// use, so an in-order core does not wait on them. Only V0-V7 and V16-V31 are
// used: V8-V15 (callee-saved in the platform ABI) are never touched.

// FMLAE(d, n, m, i): Vd.4S += Vn.4S * Vm.S[i] (FMLA by element). The Go
// assembler has no indexed form, so it is encoded directly:
// 0 1 0 01111 1 0 L M Rm 0001 H 0 Rn Rd, index i = H:L.
#define FMLAE(d, n, m, i) WORD $(0x4F801000 | (((i)&1)<<21) | ((m)<<16) | (((i)>>1)<<11) | ((n)<<5) | (d))

// Four bins: accumulator for bin l, channel quad q is V(16+2l+q).
#define TAP4(wa, wb, m) \
	FMLAE(16, wa, m, 0); FMLAE(17, wb, m, 0); \
	FMLAE(18, wa, m, 1); FMLAE(19, wb, m, 1); \
	FMLAE(20, wa, m, 2); FMLAE(21, wb, m, 2); \
	FMLAE(22, wa, m, 3); FMLAE(23, wb, m, 3)

// Two bins: V16..V19.
#define TAP2(wa, wb, m) \
	FMLAE(16, wa, m, 0); FMLAE(17, wb, m, 0); \
	FMLAE(18, wa, m, 1); FMLAE(19, wb, m, 1)

// Two bins, sixteen channels (two blocks): bin l, quad q in V(16+4l+q).
#define TAPP(wa, wb, wc, wd, m) \
	FMLAE(16, wa, m, 0); FMLAE(17, wb, m, 0); \
	FMLAE(18, wc, m, 0); FMLAE(19, wd, m, 0); \
	FMLAE(20, wa, m, 1); FMLAE(21, wb, m, 1); \
	FMLAE(22, wc, m, 1); FMLAE(23, wd, m, 1)

// One bin: V16, V17.
#define TAP1(wa, wb, m) \
	FMLAE(16, wa, m, 0); FMLAE(17, wb, m, 0)

// Store the eight channels of one bin (accumulators a, b) down a column of
// the [oc][bin] output, starting at R23 and stepping one row (R9 bytes).
#define STORECOL(a, b) \
	VST1.P	a.S[0], (R23)(R9); \
	VST1.P	a.S[1], (R23)(R9); \
	VST1.P	a.S[2], (R23)(R9); \
	VST1.P	a.S[3], (R23)(R9); \
	VST1.P	b.S[0], (R23)(R9); \
	VST1.P	b.S[1], (R23)(R9); \
	VST1.P	b.S[2], (R23)(R9); \
	VST1.P	b.S[3], (R23)(R9)

// Transpose four bin accumulators (lanes = channels) into four channel rows
// (lanes = bins) in V0..V3 and store them, advancing R23 by four rows.
#define STORE4x4(a0, a1, a2, a3) \
	VTRN1	a1.S4, a0.S4, V28.S4; \
	VTRN2	a1.S4, a0.S4, V29.S4; \
	VTRN1	a3.S4, a2.S4, V30.S4; \
	VTRN2	a3.S4, a2.S4, V31.S4; \
	VTRN1	V30.D2, V28.D2, V0.D2; \
	VTRN1	V31.D2, V29.D2, V1.D2; \
	VTRN2	V30.D2, V28.D2, V2.D2; \
	VTRN2	V31.D2, V29.D2, V3.D2; \
	VST1.P	[V0.S4], (R23)(R9); \
	VST1.P	[V1.S4], (R23)(R9); \
	VST1.P	[V2.S4], (R23)(R9); \
	VST1.P	[V3.S4], (R23)(R9)

// Tile prologue: input pointers for taps 0, 1, 2 at the tile's first bin,
// weight pointer at the block start, input-channel counter.
#define TILESTART \
	MOVD	R13, R15; \
	ADD	R8, R13, R19; \
	ADD	R8, R19, R20; \
	MOVD	R2, R21; \
	MOVD	R4, R22

// func convPackedNEON(dst, src, packed, bias []float32, inC, blocks, w, icStride, tStride int)
//
// dst is [blocks*8][w]; input (ic, tap, x) is src[ic*icStride + tap*tStride + x];
// packed is [blocks][inC][3][8]; bias has blocks*8 entries. inC, blocks and w
// must be positive; the Go wrapper checks every bound.
TEXT ·convPackedNEON(SB), NOSPLIT, $0-136
	MOVD	dst_base+0(FP), R0
	MOVD	src_base+24(FP), R1
	MOVD	packed_base+48(FP), R2
	MOVD	bias_base+72(FP), R3
	MOVD	inC+96(FP), R4
	MOVD	blocks+104(FP), R5
	MOVD	w+112(FP), R6
	MOVD	icStride+120(FP), R7
	MOVD	tStride+128(FP), R8

	LSL	$2, R7			// icStride in bytes
	LSL	$2, R8			// tStride in bytes
	LSL	$2, R6, R9		// output row bytes
	MOVD	$96, R10
	MUL	R4, R10, R10		// packed bytes per block: inC*3*8*4
	LSL	$3, R9, R11		// output bytes per block: 8 rows

	// Two bins (the deepest layers): a two-bin tile over one block has only
	// four accumulators, too few independent chains for an in-order core, so
	// process blocks in pairs: two bins x sixteen channels = eight chains.
	CMP	$2, R6
	BNE	blockLoop
pairLoop:
	CMP	$2, R5
	BLT	pairDone
	VLD1	(R3), [V16.S4, V17.S4, V18.S4, V19.S4]	// bin 0 = bias
	VLD1	(R3), [V20.S4, V21.S4, V22.S4, V23.S4]	// bin 1 = bias
	MOVD	R1, R15
	ADD	R8, R1, R19
	ADD	R8, R19, R20
	MOVD	R2, R21			// first block's weights
	ADD	R10, R2, R24		// second block's weights
	MOVD	R4, R22
	VLD1.P	(R15)(R7), [V28.S2]
	VLD1.P	32(R21), [V0.S4, V1.S4]
	VLD1.P	32(R24), [V2.S4, V3.S4]
pairIC:
	VLD1.P	(R19)(R7), [V29.S2]
	VLD1.P	32(R21), [V4.S4, V5.S4]
	VLD1.P	32(R24), [V6.S4, V7.S4]
	TAPP(0, 1, 2, 3, 28)
	VLD1.P	(R20)(R7), [V30.S2]
	VLD1.P	32(R21), [V24.S4, V25.S4]
	VLD1.P	32(R24), [V26.S4, V27.S4]
	TAPP(4, 5, 6, 7, 29)
	SUBS	$1, R22
	BEQ	pairLast
	VLD1.P	(R15)(R7), [V28.S2]
	VLD1.P	32(R21), [V0.S4, V1.S4]
	VLD1.P	32(R24), [V2.S4, V3.S4]
	TAPP(24, 25, 26, 27, 30)
	B	pairIC
pairLast:
	TAPP(24, 25, 26, 27, 30)
	MOVD	R0, R23
	STORECOL(V16, V17)
	STORECOL(V18, V19)
	ADD	$4, R0, R23
	STORECOL(V20, V21)
	STORECOL(V22, V23)
	ADD	R11, R0
	ADD	R11, R0
	ADD	R10, R2
	ADD	R10, R2
	ADD	$64, R3
	SUB	$2, R5
	B	pairLoop
pairDone:
	CBZ	R5, done

blockLoop:
	VLD1	(R3), [V26.S4, V27.S4]	// the block's eight biases
	MOVD	R0, R12			// output column of the current tile
	MOVD	R1, R13			// input column of the current tile
	MOVD	R6, R14			// bins left

x4Loop:
	CMP	$4, R14
	BLT	x2Tile
	VMOV	V26.B16, V16.B16
	VMOV	V27.B16, V17.B16
	VMOV	V26.B16, V18.B16
	VMOV	V27.B16, V19.B16
	VMOV	V26.B16, V20.B16
	VMOV	V27.B16, V21.B16
	VMOV	V26.B16, V22.B16
	VMOV	V27.B16, V23.B16
	TILESTART
	VLD1.P	(R15)(R7), [V6.S4]	// tap 0 of the first input channel
	VLD1.P	32(R21), [V0.S4, V1.S4]
x4IC:
	VLD1.P	(R19)(R7), [V7.S4]
	VLD1.P	32(R21), [V2.S4, V3.S4]
	TAP4(0, 1, 6)
	VLD1.P	(R20)(R7), [V24.S4]
	VLD1.P	32(R21), [V4.S4, V5.S4]
	TAP4(2, 3, 7)
	SUBS	$1, R22
	BEQ	x4Last
	VLD1.P	(R15)(R7), [V6.S4]	// tap 0 of the next input channel
	VLD1.P	32(R21), [V0.S4, V1.S4]
	TAP4(4, 5, 24)
	B	x4IC
x4Last:
	TAP4(4, 5, 24)
	MOVD	R12, R23
	STORE4x4(V16, V18, V20, V22)	// channels 0-3
	STORE4x4(V17, V19, V21, V23)	// channels 4-7
	ADD	$16, R12
	ADD	$16, R13
	SUB	$4, R14
	B	x4Loop

x2Tile:
	CMP	$2, R14
	BLT	x1Tile
	VMOV	V26.B16, V16.B16
	VMOV	V27.B16, V17.B16
	VMOV	V26.B16, V18.B16
	VMOV	V27.B16, V19.B16
	TILESTART
	VLD1.P	(R15)(R7), [V6.S2]
	VLD1.P	32(R21), [V0.S4, V1.S4]
x2IC:
	VLD1.P	(R19)(R7), [V7.S2]
	VLD1.P	32(R21), [V2.S4, V3.S4]
	TAP2(0, 1, 6)
	VLD1.P	(R20)(R7), [V24.S2]
	VLD1.P	32(R21), [V4.S4, V5.S4]
	TAP2(2, 3, 7)
	SUBS	$1, R22
	BEQ	x2Last
	VLD1.P	(R15)(R7), [V6.S2]
	VLD1.P	32(R21), [V0.S4, V1.S4]
	TAP2(4, 5, 24)
	B	x2IC
x2Last:
	TAP2(4, 5, 24)
	MOVD	R12, R23
	STORECOL(V16, V17)
	ADD	$4, R12, R23
	STORECOL(V18, V19)
	ADD	$8, R12
	ADD	$8, R13
	SUB	$2, R14

x1Tile:
	CBZ	R14, nextBlock
	VMOV	V26.B16, V16.B16
	VMOV	V27.B16, V17.B16
	TILESTART
	VLD1.P	(R15)(R7), V6.S[0]
	VLD1.P	32(R21), [V0.S4, V1.S4]
x1IC:
	VLD1.P	(R19)(R7), V7.S[0]
	VLD1.P	32(R21), [V2.S4, V3.S4]
	TAP1(0, 1, 6)
	VLD1.P	(R20)(R7), V24.S[0]
	VLD1.P	32(R21), [V4.S4, V5.S4]
	TAP1(2, 3, 7)
	SUBS	$1, R22
	BEQ	x1Last
	VLD1.P	(R15)(R7), V6.S[0]
	VLD1.P	32(R21), [V0.S4, V1.S4]
	TAP1(4, 5, 24)
	B	x1IC
x1Last:
	TAP1(4, 5, 24)
	MOVD	R12, R23
	STORECOL(V16, V17)

nextBlock:
	ADD	R11, R0
	ADD	R10, R2
	ADD	$32, R3
	SUBS	$1, R5
	BNE	blockLoop
done:
	RET
