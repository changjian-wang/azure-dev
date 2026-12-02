// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package extensionidentity

import (
	"regexp"
	"strings"
)

const publicName = "cu"

const (
	// Name selects the command and installation identity of this build.
	Name      = "cu-pr"
	Namespace = "ai." + Name
	Command   = "azd ai " + Name
	Usage     = Command + " <command> [options]"
)

var publicInvocation = regexp.MustCompile(`\bazd ai ` + publicName + `($|[^a-zA-Z0-9_-])`)

// ID returns the installation ID, retaining the registered ID for the public command.
func ID() string {
	return "azure.ai.content-understanding" + strings.TrimPrefix(Name, publicName)
}

// CommandText adapts authored examples, hints and project templates to this build.
func CommandText(text string) string {
	if Name == publicName {
		return text
	}
	return publicInvocation.ReplaceAllString(text, Command+"${1}")
}
