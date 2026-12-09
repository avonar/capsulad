package main

import "testing"

func TestStartupSoundRequiresOnOrOff(t *testing.T) {
	for _, args := range [][]string{nil, {"enable"}, {"on", "off"}} {
		if err := runStartupSound(args, ""); err == nil {
			t.Fatalf("args %v accepted", args)
		}
	}
}
