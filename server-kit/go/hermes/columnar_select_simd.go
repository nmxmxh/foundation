//go:build amd64 && goexperiment.simd

package hermes

import "simd/archsimd"

// selectFloat64Kernel uses the vectorized AVX2 lane on amd64 builds compiled
// with GOEXPERIMENT=simd. It evaluates 4 float64 elements per vector and packs
// 4-bit masks into 64-bit selection words, falling back to scalar when AVX2 is absent.
func selectFloat64Kernel(words []uint64, values []float64, op CompareOp, operand float64) {
	if !archsimd.X86.AVX2() || len(values) < 64 {
		selectFloat64Scalar(words, values, op, operand)
		return
	}
	target := archsimd.BroadcastFloat64x4(operand)
	n := len(values)
	wordCount := len(words)
	for wi := 0; wi < wordCount; wi++ {
		base := wi * 64
		if base+64 > n {
			selectFloat64Scalar(words[wi:], values[base:], op, operand)
			return
		}
		var word uint64
		for chunk := 0; chunk < 16; chunk++ {
			off := base + chunk*4
			v := archsimd.LoadFloat64x4Slice(values[off : off+4])
			var mask archsimd.Mask64x4
			switch op {
			case CompareEq:
				mask = v.Equal(target)
			case CompareNe:
				mask = v.NotEqual(target)
			case CompareLt:
				mask = v.Less(target)
			case CompareLe:
				mask = v.LessEqual(target)
			case CompareGt:
				mask = v.Greater(target)
			case CompareGe:
				mask = v.GreaterEqual(target)
			default:
				selectFloat64Scalar(words, values, op, operand)
				return
			}
			word |= uint64(mask.ToBits()) << (chunk * 4)
		}
		words[wi] = word
	}
}

func selectInt64Kernel(words []uint64, values []int64, op CompareOp, operand int64) {
	if !archsimd.X86.AVX2() || len(values) < 64 {
		selectInt64Scalar(words, values, op, operand)
		return
	}
	target := archsimd.BroadcastInt64x4(operand)
	n := len(values)
	wordCount := len(words)
	for wi := 0; wi < wordCount; wi++ {
		base := wi * 64
		if base+64 > n {
			selectInt64Scalar(words[wi:], values[base:], op, operand)
			return
		}
		var word uint64
		for chunk := 0; chunk < 16; chunk++ {
			off := base + chunk*4
			v := archsimd.LoadInt64x4Slice(values[off : off+4])
			var mask archsimd.Mask64x4
			switch op {
			case CompareEq:
				mask = v.Equal(target)
			case CompareNe:
				mask = v.NotEqual(target)
			case CompareLt:
				mask = v.Less(target)
			case CompareLe:
				mask = v.LessEqual(target)
			case CompareGt:
				mask = v.Greater(target)
			case CompareGe:
				mask = v.GreaterEqual(target)
			default:
				selectInt64Scalar(words, values, op, operand)
				return
			}
			word |= uint64(mask.ToBits()) << (chunk * 4)
		}
		words[wi] = word
	}
}
