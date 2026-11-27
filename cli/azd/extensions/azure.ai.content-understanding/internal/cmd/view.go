// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/viewer"
)

const maxSavedResultBytes = 64 * 1024 * 1024

func newViewCommand(openViewer viewerFactory) *cobra.Command {
	var resultPath, sourceHash, resultHash string
	cmd := &cobra.Command{
		Use:   "view <SOURCE>",
		Short: "Open a saved analysis in the bundled CU Viewer",
		Long: "Open one local document or supported image and its complete saved JSON response. " +
			"Use the paired SHA-256 digests recorded when the result was saved. " +
			"For a PDF, load adjacent <PDF>.labels.json when present. " +
			"The command does not sign in, submit analysis, or fall back to Azure. " +
			"The local viewer runs until Ctrl+C.",
		Example: `  azd ai cu view invoice.pdf --result-file invoice.pdf.result.json \
    --source-sha256 "$source_sha256" --result-sha256 "$result_sha256"
    Open the source and saved response using the SHA-256 digests recorded for that pair.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, name := range []string{"environment", "output"} {
				if cmd.Flags().Changed(name) {
					return exterrors.FromError(commandError(exterrors.CodeConflictingArguments,
						"--"+name+" does not apply when opening a saved result.",
						"Remove the option. This command opens a local browser view."))
				}
			}
			return exterrors.FromError(openSavedResult(cmd, args[0], resultPath, sourceHash, resultHash, openViewer))
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&resultPath, "result-file", "", "Complete saved analysis response as a local JSON file (required)")
	flags.StringVar(&sourceHash, "source-sha256", "", "Hexadecimal SHA-256 of the original source bytes (required)")
	flags.StringVar(&resultHash, "result-sha256", "", "Hexadecimal SHA-256 of the saved response bytes (required)")
	return cmd
}

func openSavedResult(cmd *cobra.Command, sourcePath, resultPath, sourceHash, resultHash string,
	openViewer viewerFactory,
) (resultErr error) {
	ctx := cmd.Context()
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceDigest, sourceOK := decodeSavedDigest(sourceHash)
	resultDigest, resultOK := decodeSavedDigest(resultHash)
	if !sourceOK || !resultOK {
		return commandError(exterrors.CodeViewerResultInvalid,
			"--source-sha256 and --result-sha256 must each contain 64 hexadecimal digits.",
			"Use both digests from the original source and result pair's record.")
	}
	source, err := analysis.DiscoverFile(ctx, sourcePath)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return commandError(exterrors.CodeViewerSourceInvalid,
			"The source is not a readable regular local file.",
			"Specify the original source as the positional argument.")
	}
	raw, analyzer, err := readSavedResult(ctx, resultPath, resultDigest)
	if err != nil {
		return err
	}
	session, err := openViewer(ctx, source, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, session.Close()) }()
	if err := session.ValidateSavedSource(ctx, sourceDigest); err != nil {
		return err
	}
	fieldOrders, err := viewer.NewFieldOrderStore(analyzer)
	if err != nil {
		return err
	}
	return session.Show(ctx, raw, fieldOrders)
}

func decodeSavedDigest(value string) (result [sha256.Size]byte, ok bool) {
	if len(value) != hex.EncodedLen(len(result)) {
		return result, false
	}
	_, err := hex.Decode(result[:], []byte(value))
	return result, err == nil
}

func readSavedResult(ctx context.Context, path string, expected [sha256.Size]byte) (json.RawMessage, string, error) {
	invalidFile := func() error {
		return commandError(exterrors.CodeViewerResultInvalid,
			"--result-file must point to a readable local JSON file no larger than 64 MiB.",
			"Select the complete response saved for this source.")
	}
	input, err := analysis.DiscoverFile(ctx, path)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", invalidFile()
	}
	file, err := input.Open()
	if err != nil {
		return nil, "", invalidFile()
	}
	raw, readErr := io.ReadAll(io.LimitReader(file, maxSavedResultBytes+1))
	readErr = errors.Join(readErr, file.Close())
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if readErr != nil || len(raw) > maxSavedResultBytes {
		return nil, "", invalidFile()
	}
	if sha256.Sum256(raw) != expected {
		return nil, "", commandError(exterrors.CodeViewerResultInvalid,
			"The saved response does not match --result-sha256.",
			"Select the unchanged JSON that was saved with the original source.")
	}
	analyzer, err := savedResultAnalyzer(raw)
	if err != nil {
		return nil, "", err
	}
	return raw, analyzer, nil
}

func savedResultAnalyzer(raw []byte) (string, error) {
	var response struct {
		Status string `json:"status"`
		Result struct {
			AnalyzerID string `json:"analyzerId"`
			APIVersion string `json:"apiVersion"`
			Contents   []struct {
				Kind string `json:"kind"`
			} `json:"contents"`
		} `json:"result"`
	}
	if utf8.Valid(raw) && json.Unmarshal(raw, &response) == nil &&
		strings.EqualFold(response.Status, "Succeeded") && len(response.Result.Contents) > 0 &&
		cuclient.ValidateAnalyzerID(response.Result.AnalyzerID) == nil {
		api := response.Result.APIVersion
		normalized, versionErr := cuclient.NormalizeAPIVersion(api)
		hasKinds := true
		for _, content := range response.Result.Contents {
			hasKinds = hasKinds && strings.TrimSpace(content.Kind) != ""
		}
		if versionErr == nil && normalized == api && hasKinds {
			return response.Result.AnalyzerID, nil
		}
	}
	return "", commandError(exterrors.CodeViewerResultInvalid,
		"The saved response is not a complete successful analysis with an analyzer, API version, and content.",
		"Select the full JSON saved by analyze --output json, without an extra wrapper or edits.")
}
