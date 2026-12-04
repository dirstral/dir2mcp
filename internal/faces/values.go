package faces

import (
	"math"
	"math/big"

	"github.com/dirstral/dir2mcp/internal/shots"
)

// ShotValues are the per-shot values of SPEC §8.14.5 for one shot
// [StartMS, EndMS).
type ShotValues struct {
	StartMS    int
	EndMS      int
	Frames     int // k, the number of keyframes of the shot
	FaceFrames int // keyframes of the shot with at least one kept face
	FaceCount  int // the most kept faces on one keyframe of the shot
	// FaceFrameShare is FaceFrames / Frames and LargestFaceShare is the
	// largest box area over the kept faces of the shot, each in IEEE 754
	// double precision, rounded to four decimal places.
	FaceFrameShare   float64
	LargestFaceShare float64
}

// Values derives the per-shot values of SPEC §8.14.5 for each shot of list,
// in shot order. gapMS is the keyframe gap of §8.10.5, and kept is the
// result of Keep. A keyframe time with no frame in kept is a keyframe with
// no faces.
func Values(list []shots.Shot, gapMS int, kept map[int][]Face) []ShotValues {
	out := make([]ShotValues, 0, len(list))
	for _, sh := range list {
		v := ShotValues{StartMS: sh.StartMS, EndMS: sh.EndMS}
		largest := 0.0
		for _, t := range shots.Keyframes(sh, gapMS) {
			v.Frames++
			faces := kept[t]
			if len(faces) == 0 {
				continue
			}
			v.FaceFrames++
			v.FaceCount = max(v.FaceCount, len(faces))
			for _, f := range faces {
				largest = math.Max(largest, (f.Box[2]-f.Box[0])*(f.Box[3]-f.Box[1]))
			}
		}
		if v.Frames > 0 {
			v.FaceFrameShare = Round4(float64(v.FaceFrames) / float64(v.Frames))
		}
		if v.FaceCount > 0 {
			v.LargestFaceShare = Round4(largest)
		}
		out = append(out, v)
	}
	return out
}

// Round4 rounds x to four decimal places, with a half rounded away from zero
// (SPEC §8.14.5). The rounding reads the exact value of the double x, not a
// product that a second rounding could move: a double just below a half
// rounds down, and only a double exactly at a half rounds away from zero.
// The result is the double nearest to the rounded decimal value. A value that
// is not finite is returned as is.
func Round4(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	r := new(big.Rat).SetFloat64(x)
	neg := r.Sign() < 0
	r.Abs(r)
	r.Mul(r, big.NewRat(10000, 1))
	q := new(big.Int).Quo(r.Num(), r.Denom()) // floor, since r >= 0
	frac := new(big.Rat).Sub(r, new(big.Rat).SetInt(q))
	if frac.Cmp(big.NewRat(1, 2)) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	out, _ := new(big.Rat).SetFrac(q, big.NewInt(10000)).Float64()
	if neg {
		out = -out
	}
	return out
}
