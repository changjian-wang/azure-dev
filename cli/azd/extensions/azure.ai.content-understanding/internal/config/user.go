// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package config

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/extensionidentity"
	"azure.ai.content-understanding/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

const publicUserConfigPath = "extensions.ai-content-understanding"

// ExtraHeadersSetting is shared by the public and preview builds.
const ExtraHeadersSetting = "CU_EXTRA_HEADERS"

// UserConfigPath is the namespace this build writes, even when it inherits defaults.
func UserConfigPath() string {
	return "extensions." + strings.ReplaceAll(strings.TrimPrefix(extensionidentity.ID(), "azure."), ".", "-")
}

// UserSettingPath is the azd user configuration path written by CU config commands.
func UserSettingPath(name string) string {
	if name == ExtraHeadersSetting {
		return publicUserConfigPath + "." + name
	}
	return UserConfigPath() + "." + name
}

var inheritedDefaultNames = []string{"CU_ENDPOINT", "CU_DEFAULT_ANALYZER", "CU_API_VERSION"}

// SettingNames lists the canonical CU settings supported by user defaults.
var SettingNames = slices.Concat(inheritedDefaultNames, []string{ExtraHeadersSetting})

// ValidateSettingName rejects unsupported names without echoing the input.
func ValidateSettingName(name string) error {
	switch name {
	case "CU_ENDPOINT", "CU_DEFAULT_ANALYZER", "CU_API_VERSION", ExtraHeadersSetting:
		return nil
	default:
		return invalid("unsupported_setting",
			"Supported setting names are "+strings.Join(SettingNames, ", ")+" (case-sensitive).")
	}
}

// ValidateSetting applies the same validation to stored defaults and effective settings.
func ValidateSetting(name, value string) error {
	if err := ValidateSettingName(name); err != nil {
		return err
	}
	if value == "" {
		return invalid("empty_setting", "CU settings must not be empty. Supply a value or unset the setting.")
	}
	switch name {
	case "CU_ENDPOINT":
		_, err := cuclient.NormalizeEndpoint(value)
		return err
	case "CU_DEFAULT_ANALYZER":
		return cuclient.ValidateAnalyzerID(value)
	case ExtraHeadersSetting:
		_, err := cuclient.ParseExtraHeaders(value)
		return err
	default:
		_, err := cuclient.NormalizeAPIVersion(value)
		return err
	}
}

// ReadUserDefaults reads stored defaults and fills missing requested CU settings from the public build in cu-pr.
func ReadUserDefaults(
	ctx context.Context, client *azdext.AzdClient, names []string,
) (map[string]json.RawMessage, error) {
	path := UserConfigPath()
	store := client.UserConfig()
	response, err := readUserConfig(ctx, store, path)
	if err != nil {
		return nil, err
	}
	settings := make(map[string]json.RawMessage)
	if response.GetFound() {
		if err := json.Unmarshal(response.GetValue(), &settings); err != nil || settings == nil {
			return nil, invalid("invalid_user_config", "azd user configuration "+path+" must be a JSON object.")
		}
	}
	for name := range settings {
		if isAPIKeySetting(name) {
			return nil, persistedKey()
		}
	}
	if extensionidentity.Name != "cu-pr" {
		return settings, nil
	}
	delete(settings, ExtraHeadersSetting)
	for _, name := range names {
		if _, found := settings[name]; found {
			continue
		}
		if err := ValidateSettingName(name); err != nil {
			return nil, err
		}
		inherited, err := readUserConfig(ctx, store, publicUserConfigPath+"."+name)
		if err != nil {
			return nil, err
		}
		if inherited.GetFound() {
			settings[name] = inherited.GetValue()
		}
	}
	return settings, nil
}

func readUserConfig(
	ctx context.Context, store azdext.UserConfigServiceClient, path string,
) (*azdext.GetUserConfigResponse, error) {
	response, err := store.Get(ctx, &azdext.GetUserConfigRequest{Path: path})
	if err != nil {
		return nil, exterrors.FromError(err)
	}
	if response == nil {
		return nil, invalid("invalid_user_config", "The azd host returned no user configuration response.")
	}
	return response, nil
}

// UserSetting validates a stored value only when the caller selects it.
func UserSetting(settings map[string]json.RawMessage, name string) (string, bool, error) {
	raw, found := settings[name]
	if !found {
		return "", false, nil
	}
	value, err := decodeUserSetting(raw)
	if err != nil {
		return "", true, err
	}
	if err := ValidateSetting(name, value); err != nil {
		return "", true, err
	}
	return value, true, nil
}

func decodeUserSetting(raw json.RawMessage) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", invalid("invalid_user_config", "CU user defaults must be nonempty strings.")
	}
	return value, nil
}

// LoadExtraHeaders selects one complete map from the process, project environment, or shared user defaults.
func LoadExtraHeaders(
	ctx context.Context, client *azdext.AzdClient, process, values map[string]string,
) (cuclient.ExtraHeaders, error) {
	for _, source := range []map[string]string{process, values} {
		if value, present := source[ExtraHeadersSetting]; present {
			return cuclient.ParseExtraHeaders(value)
		}
	}
	response, err := readUserConfig(ctx, client.UserConfig(), UserSettingPath(ExtraHeadersSetting))
	if err != nil || !response.GetFound() {
		return cuclient.ExtraHeaders{}, err
	}
	value, err := decodeUserSetting(response.GetValue())
	if err != nil {
		return cuclient.ExtraHeaders{}, err
	}
	return cuclient.ParseExtraHeaders(value)
}
