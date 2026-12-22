package policy

import "testing"

// A torch too old for the per_process_memory_fraction allocator key fails at its first CUDA use;
// the agent is told how to opt out, not that the job crashed.
func TestOldTorchRefusingTheVRAMCapSaysHowToOptOut(t *testing.T) {
	f := ClassifyExit(1, "RuntimeError: Unrecognized CachingAllocator option: per_process_memory_fraction")
	if f == nil || f.Kind != "torch" || f.Retry != "change" {
		t.Fatalf("got %+v", f)
	}
}
