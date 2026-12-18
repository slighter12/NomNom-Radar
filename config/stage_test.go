package config

import (
	"strings"
	"testing"
)

func TestValidateStage(t *testing.T) {
	tests := []struct {
		stage   string
		wantErr string
	}{
		{stage: "local"},
		{stage: "develop"},
		{stage: "production"},
		{stage: "", wantErr: "env.stage must be set"},
		{stage: "staging", wantErr: `got "staging"`},
	}

	for _, tt := range tests {
		t.Run(tt.stage, func(t *testing.T) {
			err := validateStage(tt.stage)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateStage(%q) error = %v", tt.stage, err)
				}

				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateStage(%q) error = %v, want %q", tt.stage, err, tt.wantErr)
			}
		})
	}
}

func TestConfigValidateRequiresStage(t *testing.T) {
	cfg := &Config{}
	ApplyDefaults(cfg)

	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "env.stage") {
		t.Fatalf("Validate() error = %v, want env.stage error", err)
	}
}
