package adapter

import (
	"testing"
	"time"

	argowfv1 "github.com/argoproj/argo-workflows/v3/pkg/apis/workflow/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateVersionedTemplateName(t *testing.T) {
	lwName := "my-workflow"

	// Get current timestamp before and after to bound the result
	beforeTs := time.Now().Unix()
	result := GenerateVersionedTemplateName(lwName)
	afterTs := time.Now().Unix()

	// Verify the name has correct prefix
	expectedPrefix := "my-workflow-template-"
	if len(result) <= len(expectedPrefix) {
		t.Errorf("Generated name too short: %s", result)
		return
	}

	if result[:len(expectedPrefix)] != expectedPrefix {
		t.Errorf("Generated name has wrong prefix: got %s, want prefix %s", result, expectedPrefix)
	}

	// Verify the timestamp is within expected range
	ts := GetTemplateTimestamp(result)
	if ts < beforeTs || ts > afterTs {
		t.Errorf("Timestamp out of expected range: got %d, want between %d and %d", ts, beforeTs, afterTs)
	}
}

func TestGenerateVersionedTemplateNameWithTimestamp(t *testing.T) {
	tests := []struct {
		name      string
		lwName    string
		timestamp int64
		expected  string
	}{
		{
			name:      "simple name",
			lwName:    "my-workflow",
			timestamp: 1736150400,
			expected:  "my-workflow-template-1736150400",
		},
		{
			name:      "name with hyphens",
			lwName:    "my-complex-workflow-name",
			timestamp: 1736150400,
			expected:  "my-complex-workflow-name-template-1736150400",
		},
		{
			name:      "single word name",
			lwName:    "workflow",
			timestamp: 1000000000,
			expected:  "workflow-template-1000000000",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := GenerateVersionedTemplateNameWithTimestamp(tt.lwName, tt.timestamp)
			if result != tt.expected {
				t.Errorf("GenerateVersionedTemplateNameWithTimestamp(%q, %d) = %q, want %q",
					tt.lwName, tt.timestamp, result, tt.expected)
			}
		})
	}
}

func TestGetTemplateTimestamp(t *testing.T) {
	tests := []struct {
		name         string
		templateName string
		expectedTs   int64
	}{
		{
			name:         "versioned template",
			templateName: "my-workflow-template-1736150400",
			expectedTs:   1736150400,
		},
		{
			name:         "versioned template with long timestamp",
			templateName: "my-workflow-template-17361504000",
			expectedTs:   17361504000,
		},
		{
			name:         "legacy template",
			templateName: "my-workflow-template",
			expectedTs:   0,
		},
		{
			name:         "complex name versioned",
			templateName: "my-complex-workflow-name-template-1736150400",
			expectedTs:   1736150400,
		},
		{
			name:         "empty string",
			templateName: "",
			expectedTs:   0,
		},
		{
			name:         "invalid format - no suffix",
			templateName: "my-workflow",
			expectedTs:   0,
		},
		{
			name:         "invalid format - wrong suffix",
			templateName: "my-workflow-tmpl",
			expectedTs:   0,
		},
		{
			name:         "template with short number (not timestamp)",
			templateName: "my-workflow-template-123",
			expectedTs:   0, // Short numbers are not valid timestamps
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := GetTemplateTimestamp(tt.templateName)
			if ts != tt.expectedTs {
				t.Errorf("GetTemplateTimestamp(%q) = %d, want %d", tt.templateName, ts, tt.expectedTs)
			}
		})
	}
}

func TestIsVersionedTemplateName(t *testing.T) {
	tests := []struct {
		name         string
		templateName string
		expected     bool
	}{
		{
			name:         "versioned template",
			templateName: "my-workflow-template-1736150400",
			expected:     true,
		},
		{
			name:         "versioned template with long timestamp",
			templateName: "my-workflow-template-17361504000",
			expected:     true,
		},
		{
			name:         "legacy template",
			templateName: "my-workflow-template",
			expected:     false,
		},
		{
			name:         "empty string",
			templateName: "",
			expected:     false,
		},
		{
			name:         "invalid format",
			templateName: "my-workflow",
			expected:     false,
		},
		{
			name:         "template with short number",
			templateName: "my-workflow-template-123",
			expected:     false, // 123 is only 3 digits, not 10+
		},
		{
			name:         "complex name versioned",
			templateName: "my-complex-workflow-name-template-1736150400",
			expected:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsVersionedTemplateName(tt.templateName)
			if result != tt.expected {
				t.Errorf("IsVersionedTemplateName(%q) = %v, want %v", tt.templateName, result, tt.expected)
			}
		})
	}
}

func TestExtractLakeFlowName(t *testing.T) {
	tests := []struct {
		name         string
		templateName string
		expectedLW   string
	}{
		{
			name:         "versioned template",
			templateName: "my-workflow-template-1736150400",
			expectedLW:   "my-workflow",
		},
		{
			name:         "legacy template",
			templateName: "my-workflow-template",
			expectedLW:   "my-workflow",
		},
		{
			name:         "complex name versioned",
			templateName: "my-complex-workflow-name-template-1736150400",
			expectedLW:   "my-complex-workflow-name",
		},
		{
			name:         "complex name legacy",
			templateName: "my-complex-workflow-name-template",
			expectedLW:   "my-complex-workflow-name",
		},
		{
			name:         "empty string",
			templateName: "",
			expectedLW:   "",
		},
		{
			name:         "invalid format",
			templateName: "my-workflow",
			expectedLW:   "",
		},
		{
			name:         "just suffix",
			templateName: "-template",
			expectedLW:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lwName := ExtractLakeFlowName(tt.templateName)
			if lwName != tt.expectedLW {
				t.Errorf("ExtractLakeFlowName(%q) = %q, want %q", tt.templateName, lwName, tt.expectedLW)
			}
		})
	}
}

func TestCompareTemplateVersions(t *testing.T) {
	tests := []struct {
		name     string
		t1       string
		t2       string
		expected int // -1, 0, or 1
	}{
		{
			name:     "t1 older than t2",
			t1:       "my-workflow-template-1736150000",
			t2:       "my-workflow-template-1736150400",
			expected: -1,
		},
		{
			name:     "t1 newer than t2",
			t1:       "my-workflow-template-1736150400",
			t2:       "my-workflow-template-1736150000",
			expected: 1,
		},
		{
			name:     "same timestamp",
			t1:       "my-workflow-template-1736150400",
			t2:       "my-workflow-template-1736150400",
			expected: 0,
		},
		{
			name:     "both legacy",
			t1:       "my-workflow-template",
			t2:       "my-workflow-template",
			expected: 0,
		},
		{
			name:     "legacy vs versioned (legacy is older)",
			t1:       "my-workflow-template",
			t2:       "my-workflow-template-1736150400",
			expected: -1,
		},
		{
			name:     "versioned vs legacy (versioned is newer)",
			t1:       "my-workflow-template-1736150400",
			t2:       "my-workflow-template",
			expected: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CompareTemplateVersions(tt.t1, tt.t2)
			if result != tt.expected {
				t.Errorf("CompareTemplateVersions(%q, %q) = %d, want %d", tt.t1, tt.t2, result, tt.expected)
			}
		})
	}
}

func TestAllocateTemplateVersionName(t *testing.T) {
	t.Run("no seen timestamps uses now", func(t *testing.T) {
		assert.Equal(t, "flow-template-1736150400",
			AllocateTemplateVersionName("flow", 1736150400, nil))
	})

	t.Run("advances past an equal timestamp", func(t *testing.T) {
		// An existing version at the same second must not be reused for a new version.
		assert.Equal(t, "flow-template-1736150401",
			AllocateTemplateVersionName("flow", 1736150400, []int64{1736150400}))
	})

	t.Run("advances past a newer timestamp (clock skew)", func(t *testing.T) {
		assert.Equal(t, "flow-template-1736150401",
			AllocateTemplateVersionName("flow", 1736150000, []int64{1736150400}))
	})

	t.Run("deterministic for identical inputs", func(t *testing.T) {
		a := AllocateTemplateVersionName("flow", 1736150400, []int64{1736150200})
		b := AllocateTemplateVersionName("flow", 1736150400, []int64{1736150200})
		assert.Equal(t, a, b)
	})
}

func TestIsRerunTemplateName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected bool
	}{
		{"resubmit rerun", "flow-template-1736150400-resubmit-abc123", true},
		{"retry rerun", "flow-template-1736150400-retry-abc123", true},
		{"plain versioned", "flow-template-1736150400", false},
		{"legacy", "flow-template", false},
		{"lakeflow name contains retry", "policy-retry-flow-template-1736150400", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsRerunTemplateName(tt.input))
		})
	}
}

func TestWorkflowTemplateContentHash(t *testing.T) {
	base := func() *argowfv1.WorkflowTemplate {
		return &argowfv1.WorkflowTemplate{
			Spec: argowfv1.WorkflowSpec{
				Entrypoint: "main",
				Templates: []argowfv1.Template{
					{Name: "main", DAG: &argowfv1.DAGTemplate{Tasks: []argowfv1.DAGTask{{Name: "a", Template: "a"}}}},
					{Name: "a"},
				},
			},
		}
	}

	t.Run("equal specs hash equally regardless of metadata", func(t *testing.T) {
		a, b := base(), base()
		a.Name = "flow-template-1"
		b.Name = "flow-template-2"
		a.Labels = map[string]string{"x": "1"}
		b.Labels = map[string]string{"x": "2"}
		a.SetResourceVersion("1")
		assert.Equal(t, WorkflowTemplateContentHash(a), WorkflowTemplateContentHash(b),
			"content hash must ignore name, labels, and resourceVersion")
	})

	t.Run("different topology hashes differently", func(t *testing.T) {
		a := base()
		b := base()
		b.Spec.Templates = append(b.Spec.Templates, argowfv1.Template{Name: "b"})
		assert.NotEqual(t, WorkflowTemplateContentHash(a), WorkflowTemplateContentHash(b))
	})

	t.Run("nil template hashes empty", func(t *testing.T) {
		assert.Equal(t, "", WorkflowTemplateContentHash(nil))
	})

	t.Run("stable across repeated calls", func(t *testing.T) {
		wt := base()
		require.NotEmpty(t, WorkflowTemplateContentHash(wt))
		assert.Equal(t, WorkflowTemplateContentHash(wt), WorkflowTemplateContentHash(wt))
	})
}
