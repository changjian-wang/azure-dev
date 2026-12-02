// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"azure.ai.content-understanding/internal/extensionidentity"

	"go.yaml.in/yaml/v3"
)

func main() {
	if err := syncManifest("extension.yaml"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func syncManifest(path string) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var manifest yaml.Node
	if err := yaml.Unmarshal(body, &manifest); err != nil {
		return fmt.Errorf("parse extension manifest: %w", err)
	}
	if len(manifest.Content) != 1 || manifest.Content[0].Kind != yaml.MappingNode {
		return errors.New("extension manifest must be a YAML mapping")
	}
	values := map[string]string{
		"id": extensionidentity.ID(), "namespace": extensionidentity.Namespace, "usage": extensionidentity.Usage,
	}
	fields := manifest.Content[0].Content
	for index := 0; index < len(fields); index += 2 {
		key, value := fields[index], fields[index+1]
		if replacement, ok := values[key.Value]; ok {
			if value.Kind != yaml.ScalarNode {
				return fmt.Errorf("extension manifest %s must be a scalar", key.Value)
			}
			value.SetString(replacement)
			delete(values, key.Value)
		}
	}
	if len(values) != 0 {
		return errors.New("extension manifest must contain id, namespace and usage")
	}
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(4)
	if err := encoder.Encode(&manifest); err != nil {
		return fmt.Errorf("encode extension manifest: %w", err)
	}
	if bytes.Equal(body, output.Bytes()) {
		return nil
	}
	return os.WriteFile(path, output.Bytes(), 0o644)
}
