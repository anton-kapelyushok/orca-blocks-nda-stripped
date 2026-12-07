package main

import "testing"

func TestRequestedEnvVolumeSizeBytes(t *testing.T) {
	const base = int64(512 * 1024 * 1024)

	tests := []struct {
		name string
		req  envRunRequest
		want int64
	}{
		{
			name: "defaults to base size",
			req:  envRunRequest{},
			want: base,
		},
		{
			name: "uses requested bytes",
			req:  envRunRequest{VolumeSizeBytes: 1024 * 1024 * 1024},
			want: 1024 * 1024 * 1024,
		},
		{
			name: "uses requested mib",
			req:  envRunRequest{VolumeSizeMB: 1024},
			want: 1024 * 1024 * 1024,
		},
		{
			name: "mib overrides bytes",
			req:  envRunRequest{VolumeSizeBytes: 768 * 1024 * 1024, VolumeSizeMB: 1024},
			want: 1024 * 1024 * 1024,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := requestedEnvVolumeSizeBytes(tt.req, base)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("size = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestRequestedEnvVolumeSizeBytesRejectsInvalidSizes(t *testing.T) {
	const base = int64(512 * 1024 * 1024)

	tests := []struct {
		name string
		req  envRunRequest
	}{
		{
			name: "negative bytes",
			req:  envRunRequest{VolumeSizeBytes: -1},
		},
		{
			name: "negative mib",
			req:  envRunRequest{VolumeSizeMB: -1},
		},
		{
			name: "smaller than base",
			req:  envRunRequest{VolumeSizeMB: 128},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := requestedEnvVolumeSizeBytes(tt.req, base); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
