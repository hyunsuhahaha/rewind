package main

import (
	"encoding/json"
	"errors"
	"os"

	"rewind/internal/bundle"
	"rewind/internal/snapshot"
)

// indicatorEval prints every indicator of a bundle's trigger keyframe against
// the baseline that ends at faultStart (experiment L).
func indicatorEval(dir string, faultStart uint64, label string) error {
	kfs, err := bundle.ReadKeyframes(dir)
	if err != nil {
		return err
	}
	var at *snapshot.Keyframe
	for _, k := range kfs {
		if k.Reason == "trigger" {
			at = k
		}
	}
	if at == nil {
		return errors.New("no trigger keyframe in bundle")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"label": label, "keyframes": len(kfs), "trigger_seq": at.Seq,
		"indicators": snapshot.Compare(kfs, faultStart, at),
	})
}
