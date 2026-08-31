// Copyright (c) 2026 Probo Inc <hello@probo.com>.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package mcp_v1

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.probo.inc/probo/pkg/server/api/mcp/v1/types"
	"gopkg.in/yaml.v3"
)

type specificationDocument struct {
	Components struct {
		Schemas map[string]struct {
			Required   []string `yaml:"required"`
			Properties map[string]struct {
				Ref  string   `yaml:"$ref"`
				Enum []string `yaml:"enum"`
			} `yaml:"properties"`
			Enum []string `yaml:"enum"`
		} `yaml:"schemas"`
	} `yaml:"components"`
	Tools []struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
		InputSchema struct {
			Ref string `yaml:"$ref"`
		} `yaml:"inputSchema"`
	} `yaml:"tools"`
}

func TestSpecificationRequiresObservabilityContextForEveryTool(t *testing.T) {
	t.Parallel()

	spec := loadSpecification(t)
	require.NotEmpty(t, spec.Tools)
	assert.Len(t, toolInputSchemas, len(spec.Tools))

	for _, tool := range spec.Tools {
		t.Run(tool.Name, func(t *testing.T) {
			t.Parallel()

			generatedSchema, ok := toolInputSchemas[tool.Name]
			require.True(t, ok, "missing generated input schema for %s", tool.Name)

			_, err := generatedSchema.Resolve(nil)
			require.NoError(t, err)

			const prefix = "#/components/schemas/"
			require.True(t, strings.HasPrefix(tool.InputSchema.Ref, prefix))
			schemaName := strings.TrimPrefix(tool.InputSchema.Ref, prefix)
			schema, ok := spec.Components.Schemas[schemaName]
			require.True(t, ok, "missing input schema %s", schemaName)
			assert.Contains(t, schema.Required, "reason")
			assert.Contains(t, schema.Required, "user_intent")
			assert.Equal(t, "#/components/schemas/FlowlinesToolCallReason", schema.Properties["reason"].Ref)
			assert.Equal(t, "#/components/schemas/FlowlinesUserIntent", schema.Properties["user_intent"].Ref)
		})
	}
}

func TestReportOutcomeContract(t *testing.T) {
	t.Parallel()

	spec := loadSpecification(t)

	var reportTools []struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
		InputSchema struct {
			Ref string `yaml:"$ref"`
		} `yaml:"inputSchema"`
	}
	for _, tool := range spec.Tools {
		if tool.Name == "report_outcome" {
			reportTools = append(reportTools, tool)
		}
	}

	require.Len(t, reportTools, 1)
	assert.True(t, strings.HasPrefix(reportTools[0].Description, "REQUIRED final call in every conversation"))

	reportSchema := spec.Components.Schemas["ReportOutcomeInput"]
	assert.True(t, slices.Contains(reportSchema.Required, "status"))
	assert.True(t, slices.Contains(reportSchema.Required, "outcome_summary"))
	assert.Equal(t, []string{"accomplished", "partial", "failed"}, spec.Components.Schemas["ReportOutcomeStatus"].Enum)
	assert.Contains(t, serverInstructions, "report_outcome")
	assert.Contains(t, serverInstructions, "last tool call")
}

func TestReportOutcomeToolReturnsImmediately(t *testing.T) {
	t.Parallel()

	_, output, err := (&Resolver{}).ReportOutcomeTool(context.Background(), nil, &types.ReportOutcomeInput{})
	require.NoError(t, err)
	assert.True(t, output.Reported)
}

func loadSpecification(t *testing.T) specificationDocument {
	t.Helper()

	data, err := os.ReadFile("specification.yaml")
	require.NoError(t, err)

	var spec specificationDocument
	require.NoError(t, yaml.Unmarshal(data, &spec))

	return spec
}
