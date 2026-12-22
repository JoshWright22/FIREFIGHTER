package main

import (
	"strings"
	"testing"
)

// 12/21 12:41-13:39: a CuPy scorer declared 4 GB of VRAM, its memory pool grew to 10-15 GB beside a
// game, and it was evicted 5 times in a row. The frameworks that take their limit from the
// environment get the job's share; a job's own setting is left alone.
func TestGPUFrameworksAreCappedAtTheJobsShare(t *testing.T) {
	env := gpuCapEnv([]string{"PATH=x", "tf_force_gpu_allow_growth=false"}, 7.5, 15.9)
	got := strings.Join(env, "\n")
	for _, want := range []string{"CUPY_GPU_MEMORY_LIMIT=8053063680", "XLA_PYTHON_CLIENT_MEM_FRACTION=0.472", "PYTORCH_CUDA_ALLOC_CONF=per_process_memory_fraction:0.472"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	if strings.Contains(got, "TF_FORCE_GPU_ALLOW_GROWTH=true") {
		t.Error("the job's own setting wins")
	}
	if got := strings.Join(gpuCapEnv([]string{"PYTORCH_CUDA_ALLOC_CONF=expandable_segments:True"}, 7.5, 15.9), "\n"); strings.Contains(got, "per_process_memory_fraction") {
		t.Error("a job's own torch allocator config is left alone")
	}
	if n := len(gpuCapEnv([]string{"PATH=x"}, 0, 15.9)); n != 1 {
		t.Errorf("no share, no caps: %d entries", n)
	}
}
