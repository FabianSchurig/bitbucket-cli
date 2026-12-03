package workflow

import "testing"

func TestGlob(t *testing.T) {
	tests := []struct {
		pattern, s string
		want       bool
	}{
		{"*[bot]", "renovate[bot]", true},
		{"*[bot]", "robot", false},
		{"SonarQube*", "SonarQube Cloud", true},
		{"SonarQube*", "Sonar", false},
		{"J?nkins", "Jenkins", true},
		{"*", "", true},
		{"a*b*c", "aXbYbZc", true},
		{"a*b*c", "aXbYbZ", false},
		{"*", "*abc", true},
		{"*[bot]", "*foo[bot]", true},
		{"a*", "a*", true},
	}
	for _, tt := range tests {
		if got := glob(tt.pattern, tt.s); got != tt.want {
			t.Errorf("glob(%q, %q) = %v, want %v", tt.pattern, tt.s, got, tt.want)
		}
	}
}
