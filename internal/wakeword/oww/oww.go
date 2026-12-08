// Package oww implements the openWakeWord feature frontend and speech-embedding
// network in pure Go.
//
// The weights are derived from the Apache-2.0 assets published by openWakeWord
// (the melspectrogram model and Google's speech-embedding network, itself
// Apache-2.0) and are exported by tools/export_oww.py. No CC BY-NC-SA asset is
// bundled: the pre-trained wake-word models and the negative-features dataset are
// not redistributable here.
//
// Pipeline: 16 kHz mono → 512-point STFT (Hann-400 centred, hop 160) → 32-bin mel
// → 10·log10 → /10+2 → 76-frame windows stepped by 8 frames → 96-dim embeddings.
// Frontend executes the network incrementally: every layer keeps a sliding run
// of activations and only evaluates the positions a new window adds, while
// Embedder retains the from-scratch path for parity tests and offline export.
// A keyword classifier consumes the embedding stream; it is not part of this
// package.
package oww

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed oww.bin
var weightsBlob []byte

//go:embed oww.json
var manifestJSON []byte

// Manifest describes the exported tensors and the layer sequence.
type Manifest struct {
	Version int               `json:"version"`
	Source  map[string]string `json:"source"`
	Tensors []TensorInfo      `json:"tensors"`
	Layers  []map[string]any  `json:"layers"`
}

type TensorInfo struct {
	Name   string `json:"name"`
	Shape  []int  `json:"shape"`
	Offset int    `json:"offset"` // in float32 units
	Count  int    `json:"count"`
}

// Assets is the loaded weight set.
type Assets struct {
	Manifest Manifest
	tensors  map[string][]float32
	// packed holds the weights of the convolutions that run on the packed
	// kernels (conv.go), already in the blocked layout. Those tensors are
	// repacked once at load time and are not also kept in tensors, so the
	// weights exist in memory only once.
	packed map[string][]float32
}

var loaded *Assets

// Load decodes the embedded weights once.
func Load() (*Assets, error) {
	if loaded != nil {
		return loaded, nil
	}
	var m Manifest
	if err := json.Unmarshal(manifestJSON, &m); err != nil {
		return nil, fmt.Errorf("oww: manifest: %w", err)
	}
	if m.Version != 1 {
		return nil, fmt.Errorf("oww: unsupported asset version %d", m.Version)
	}
	a := &Assets{Manifest: m, tensors: make(map[string][]float32, len(m.Tensors))}
	for _, t := range m.Tensors {
		end := (t.Offset + t.Count) * 4
		if t.Offset < 0 || end > len(weightsBlob) || end < 0 {
			return nil, fmt.Errorf("oww: tensor %s out of range", t.Name)
		}
		raw := weightsBlob[t.Offset*4 : end]
		values := make([]float32, t.Count)
		for i := 0; i < t.Count; i++ {
			bits := uint32(raw[i*4]) | uint32(raw[i*4+1])<<8 | uint32(raw[i*4+2])<<16 | uint32(raw[i*4+3])<<24
			values[i] = mathFromBits(bits)
		}
		a.tensors[t.Name] = values
	}
	if _, ok := a.tensors["melW"]; !ok {
		return nil, fmt.Errorf("oww: mel filterbank missing")
	}
	a.packWeights()
	loaded = a
	return a, nil
}

// packWeights moves the weights of every convolution the packed kernels can
// evaluate exactly into the blocked layout. A weight tensor is packed only when
// exactly one layer names it.
func (a *Assets) packWeights() {
	type use struct {
		kind    packedKind
		in, out int
		bias    string
	}
	uses := map[string][]use{}
	for _, spec := range a.Manifest.Layers {
		if op, _ := spec["op"].(string); op != "conv" {
			continue
		}
		wName, _ := spec["w"].(string)
		bName, hasBias := spec["b"].(string)
		in, out := intOf(spec["in"]), intOf(spec["out"])
		kind := packableShape(intOf(spec["kh"]), intOf(spec["kw"]), intOf(spec["pt"]), intOf(spec["pb"]),
			intOf(spec["pl"]), intOf(spec["pr"]), in, out, hasBias)
		uses[wName] = append(uses[wName], use{kind, in, out, bName})
	}
	a.packed = make(map[string][]float32)
	for wName, us := range uses {
		u := us[0]
		if len(us) != 1 || u.kind == packedNone {
			continue
		}
		weights, ok := a.tensors[wName]
		bias, okB := a.tensors[u.bias]
		if !ok || !okB {
			continue
		}
		if p := packConv(u.kind, weights, bias, u.in, u.out); p != nil {
			a.packed[wName] = p
			delete(a.tensors, wName)
		}
	}
}

// packedLen is the length of a packed weight tensor.
func packedLen(in, out int) int {
	return (out + convBlock - 1) / convBlock * in * 3 * convBlock
}

// Tensor returns a named float32 tensor in its exported layout. Weights of the
// packed convolutions are held only in packed form and are not returned.
func (a *Assets) Tensor(name string) ([]float32, bool) {
	v, ok := a.tensors[name]
	return v, ok
}
