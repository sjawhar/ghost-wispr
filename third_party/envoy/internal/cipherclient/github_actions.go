package cipherclient

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
)

type WorkflowRunTokenFile struct {
	Path string
}

func NewWorkflowRunTokenFile(path string) *WorkflowRunTokenFile {
	return &WorkflowRunTokenFile{Path: path}
}

func (f *WorkflowRunTokenFile) Token(context.Context) (string, string, error) {
	data, err := os.ReadFile(f.Path)
	if err != nil {
		return "", "", fmt.Errorf("read the workflow run's token %s: %w", f.Path, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", "", fmt.Errorf("the workflow run's token %s is empty", f.Path)
	}
	return token, oauthwire.SubjectTokenTypeGitHub, nil
}

func (f *WorkflowRunTokenFile) Describe() string {
	return "the workflow run's token " + f.Path
}
