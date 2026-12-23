package artifact

import (
	"bytes"
	"io"
	"slices"
	"testing"
)

func TestStrictResumeChunksNeverCrossUnselectedBytes(t *testing.T) {
	first := int64(123)
	end := first + resumeChunkSize + 7
	chunks := strictChunks(shardRanges{requests: []byteRange{
		{first, end},
		{end + 11, end + 13},
	}})
	want := []byteRange{{first, first + resumeChunkSize}, {first + resumeChunkSize, end}, {end + 11, end + 13}}
	if !slices.Equal(chunks, want) {
		t.Fatalf("strict chunking changed the selected ranges: %v", chunks)
	}
}

func TestHubRangePlanMergesNearbyTensors(t *testing.T) {
	shard := File{Name: "model.safetensors", Size: 8 << 20}
	plan := HubPlan{Adaptive: true, Version: HubRangeVersion, Stages: []HubStage{{
		Tensors: map[string]string{"a": shard.Name, "b": shard.Name, "c": shard.Name},
		Ranges: map[string]hubTensor{
			"a": {DType: "U8", Shape: []int64{4}, Offsets: []int64{16, 20}},
			"b": {DType: "U8", Shape: []int64{4}, Offsets: []int64{24, 28}},
			"c": {DType: "U8", Shape: []int64{1}, Offsets: []int64{3 << 20, 3<<20 + 1}},
		},
	}}}
	got, ok := plan.rangesForShard(0, shard)
	want := []byteRange{{16, 28}, {3 << 20, 3<<20 + 1}}
	if !ok || !slices.Equal(got.requests, want) || got.download != 13 || got.size != int64(len(got.header))+9 {
		t.Fatalf("unexpected range plan: %+v, enabled = %v", got, ok)
	}
	var dst bytes.Buffer
	next, err := copyTensorRanges(&dst, bytes.NewBufferString("abcd----efgh"), got.requests[0], got.tensors, 0)
	if err != nil || next != 2 || dst.String() != "abcdefgh" {
		t.Fatalf("copy included unassigned bytes: %q, next=%d err=%v", dst.String(), next, err)
	}
	_, err = copyTensorRanges(io.Discard, bytes.NewBufferString("xextra"), got.requests[1], got.tensors, next)
	if err == nil {
		t.Fatal("accepted bytes beyond the authenticated range layout")
	}
	shard.Size = minimumRangeSavings
	if _, ok := plan.rangesForShard(0, shard); ok {
		t.Fatal("should not slice when savings are below the minimum")
	}
}

func TestHubRangePlanKeepsWholeShardWhenMostWeightsAreNeeded(t *testing.T) {
	shard := File{Name: "model.safetensors", Size: 8 << 20}
	plan := HubPlan{Adaptive: true, Version: HubRangeVersion, Stages: []HubStage{{
		Tensors: map[string]string{"a": shard.Name},
		Ranges:  map[string]hubTensor{"a": {DType: "U8", Shape: []int64{7 << 20}, Offsets: []int64{32, 7<<20 + 32}}},
	}}}
	if _, ok := plan.rangesForShard(0, shard); ok {
		t.Fatal("whole-shard transfer should be selected when most weights are needed")
	}
}
