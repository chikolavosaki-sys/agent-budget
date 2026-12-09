package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestChooseMode(t *testing.T) {
	tests := []struct {
		name         string
		budgetSource string
		agentsFile   string
		want         mode
		wantErr      bool
	}{
		{name: "nothing set: watch-only", want: modeWatchOnly},
		{name: "agents file", agentsFile: "agents.json", want: modeFile},
		{name: "kubernetes", budgetSource: "kubernetes", want: modeKubernetes},
		{name: "both set is an error", budgetSource: "kubernetes", agentsFile: "agents.json", wantErr: true},
		{name: "unknown source is an error", budgetSource: "redis", wantErr: true},
		{name: "values are case-sensitive", budgetSource: "Kubernetes", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := chooseMode(tt.budgetSource, tt.agentsFile)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("mode = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestReadyHandler(t *testing.T) {
	for _, tt := range []struct {
		ready bool
		want  int
	}{
		{ready: false, want: http.StatusServiceUnavailable},
		{ready: true, want: http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		readyHandler(func() bool { return tt.ready }).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != tt.want {
			t.Errorf("ready=%v: status %d, want %d", tt.ready, rec.Code, tt.want)
		}
	}
}
