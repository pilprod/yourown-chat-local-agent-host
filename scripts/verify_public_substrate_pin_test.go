package main

import (
	"strings"
	"testing"
)

func TestVerifyPublicSubstratePin(t *testing.T) {
	for _, test := range []struct {
		name    string
		require string
		replace string
		wantErr string
	}{
		{
			name:    "current placeholder is blocked",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0"}]`,
			wantErr: "blocked until ExternalSlot Substrate",
		},
		{
			name:    "zero pseudo version is blocked",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0-00010101000000-000000000000"}]`,
			wantErr: "blocked until ExternalSlot Substrate",
		},
		{
			name:    "direct immutable version",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v1.2.3"}]`,
		},
		{
			name:    "direct immutable pseudo version",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0-20260830120000-0123456789ab"}]`,
		},
		{
			name:    "exact public fork version",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0"}]`,
			replace: `[{"Old":{"Path":"github.com/agent-substrate/substrate"},"New":{"Path":"github.com/pilprod/substrate","Version":"v0.1.0"}}]`,
		},
		{
			name:    "applicable version-qualified public fork",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0"}]`,
			replace: `[{"Old":{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0"},"New":{"Path":"github.com/pilprod/substrate","Version":"v0.1.0"}}]`,
		},
		{
			name:    "irrelevant version-qualified replacement cannot bypass placeholder",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0"}]`,
			replace: `[{"Old":{"Path":"github.com/agent-substrate/substrate","Version":"v1.2.3"},"New":{"Path":"github.com/pilprod/substrate","Version":"v0.1.0"}}]`,
			wantErr: "blocked until ExternalSlot Substrate",
		},
		{
			name:    "different fork is not a release fallback",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0"}]`,
			replace: `[{"Old":{"Path":"github.com/agent-substrate/substrate"},"New":{"Path":"github.com/kagent-dev/substrate","Version":"v0.1.0"}}]`,
			wantErr: "exact public github.com/pilprod/substrate replacement",
		},
		{
			name:    "local Substrate replacement",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0"}]`,
			replace: `[{"Old":{"Path":"github.com/agent-substrate/substrate"},"New":{"Path":"../substrate"}}]`,
			wantErr: "local filesystem replacements",
		},
		{
			name:    "unrelated local replacement",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v1.2.3"}]`,
			replace: `[{"Old":{"Path":"example.com/dependency"},"New":{"Path":"../dependency"}}]`,
			wantErr: "local filesystem replacements",
		},
		{
			name:    "unapproved public fork",
			require: `[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0"}]`,
			replace: `[{"Old":{"Path":"github.com/agent-substrate/substrate"},"New":{"Path":"example.com/substrate","Version":"v1.2.3"}}]`,
			wantErr: "exact public github.com/pilprod/substrate replacement",
		},
		{
			name:    "missing requirement",
			require: `[]`,
			wantErr: "exactly one github.com/agent-substrate/substrate dependency",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			replacement := test.replace
			if replacement == "" {
				replacement = `[]`
			}
			moduleJSON := `{"Require":` + test.require + `,"Replace":` + replacement + `}`
			err := verifyPublicSubstratePin([]byte(moduleJSON))
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("verifyPublicSubstratePin() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("verifyPublicSubstratePin() error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestVerifyPublicSubstratePinRejectsInvalidModuleJSON(t *testing.T) {
	if err := verifyPublicSubstratePin([]byte(`{"Require":`)); err == nil || !strings.Contains(err.Error(), "decode release module graph") {
		t.Fatalf("verifyPublicSubstratePin() error = %v", err)
	}
}

func TestPublicSubstratePinReturnsEffectivePublicModule(t *testing.T) {
	moduleJSON := []byte(`{
  "Require":[{"Path":"github.com/agent-substrate/substrate","Version":"v0.0.0"}],
  "Replace":[{"Old":{"Path":"github.com/agent-substrate/substrate"},"New":{"Path":"github.com/pilprod/substrate","Version":"v0.1.0"}}]
}`)
	pin, err := publicSubstratePin(moduleJSON)
	if err != nil {
		t.Fatal(err)
	}
	if pin.Path != publicSubstrateFork || pin.Version != "v0.1.0" {
		t.Fatalf("publicSubstratePin() = %#v", pin)
	}
}

func TestPublicSubstratePinIgnoresIrrelevantVersionQualifiedReplacement(t *testing.T) {
	moduleJSON := []byte(`{
  "Require":[{"Path":"github.com/agent-substrate/substrate","Version":"v1.2.3"}],
  "Replace":[{"Old":{"Path":"github.com/agent-substrate/substrate","Version":"v9.9.9"},"New":{"Path":"github.com/pilprod/substrate","Version":"v0.1.0"}}]
}`)
	pin, err := publicSubstratePin(moduleJSON)
	if err != nil {
		t.Fatal(err)
	}
	if pin.Path != upstreamSubstrateModule || pin.Version != "v1.2.3" {
		t.Fatalf("publicSubstratePin() = %#v", pin)
	}
}

func TestVerifyPublicDownloadRequiresExactPinAndCommittedChecksums(t *testing.T) {
	pin := moduleVersion{Path: upstreamSubstrateModule, Version: "v1.2.3"}
	download := []byte(`{"Path":"github.com/agent-substrate/substrate","Version":"v1.2.3","Sum":"h1:module","GoModSum":"h1:gomod"}`)
	goSum := []byte("github.com/agent-substrate/substrate v1.2.3 h1:module\n" +
		"github.com/agent-substrate/substrate v1.2.3/go.mod h1:gomod\n")
	if err := verifyPublicDownload(pin, download, goSum); err != nil {
		t.Fatalf("verifyPublicDownload() error = %v", err)
	}

	for _, test := range []struct {
		name     string
		download []byte
		goSum    []byte
		want     string
	}{
		{name: "wrong version", download: []byte(`{"Path":"github.com/agent-substrate/substrate","Version":"v1.2.4","Sum":"h1:module","GoModSum":"h1:gomod"}`), goSum: goSum, want: "does not match"},
		{name: "proxy error", download: []byte(`{"Path":"github.com/agent-substrate/substrate","Version":"v1.2.3","Error":"not found"}`), goSum: goSum, want: "cannot be resolved"},
		{name: "missing committed module sum", download: download, goSum: []byte("github.com/agent-substrate/substrate v1.2.3/go.mod h1:gomod\n"), want: "missing exact committed"},
		{name: "missing committed go.mod sum", download: download, goSum: []byte("github.com/agent-substrate/substrate v1.2.3 h1:module\n"), want: "missing exact committed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := verifyPublicDownload(pin, test.download, test.goSum)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("verifyPublicDownload() error = %v, want %q", err, test.want)
			}
		})
	}
}
