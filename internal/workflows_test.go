// SPDX-License-Identifier: Apache-2.0

package internal

import (
	"os"
	"path/filepath"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Superseded CI runs are cancelled to free the shared runner queue; a release
// run is never cancelled part-way through tagging or publishing.
func TestWorkflowConcurrencySettings(t *testing.T) {
	for _, tc := range []struct {
		file, group string
		cancel      bool
	}{
		{"ci.yml", "${{ github.workflow }}-${{ github.ref }}", true},
		{"release.yml", "release-factory", false},
	} {
		t.Run(tc.file, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", ".github", "workflows", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			var workflow struct {
				Concurrency struct {
					Group  string `yaml:"group"`
					Cancel *bool  `yaml:"cancel-in-progress"`
				} `yaml:"concurrency"`
			}
			if err := yaml.Unmarshal(data, &workflow); err != nil {
				t.Fatal(err)
			}
			got := workflow.Concurrency
			if got.Group != tc.group {
				t.Errorf("concurrency group = %q, want %q", got.Group, tc.group)
			}
			if got.Cancel == nil {
				t.Fatalf("cancel-in-progress is not set, want %t", tc.cancel)
			}
			if *got.Cancel != tc.cancel {
				t.Errorf("cancel-in-progress = %t, want %t", *got.Cancel, tc.cancel)
			}
		})
	}
}
