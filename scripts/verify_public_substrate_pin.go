package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
)

const (
	upstreamSubstrateModule = "github.com/agent-substrate/substrate"
	publicSubstrateFork     = "github.com/pilprod/substrate"
)

var immutableModuleVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z][0-9A-Za-z.-]*)?$`)

type moduleEditJSON struct {
	Require []moduleVersion `json:"Require"`
	Replace []moduleReplace `json:"Replace"`
}

type moduleVersion struct {
	Path    string `json:"Path"`
	Version string `json:"Version"`
}

type moduleReplace struct {
	Old moduleVersion `json:"Old"`
	New moduleVersion `json:"New"`
}

func main() {
	resolvePublic := false
	switch {
	case len(os.Args) == 1:
	case len(os.Args) == 2 && os.Args[1] == "--resolve-public":
		resolvePublic = true
	default:
		fmt.Fprintln(os.Stderr, "usage: verify-public-substrate-pin [--resolve-public]")
		os.Exit(2)
	}

	command := exec.Command("go", "mod", "edit", "-json")
	command.Env = environmentWith(map[string]string{"GOWORK": "off"})
	moduleJSON, err := command.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			fmt.Fprintf(os.Stderr, "read release module graph: %s", exitErr.Stderr)
		} else {
			fmt.Fprintf(os.Stderr, "read release module graph: %v\n", err)
		}
		os.Exit(1)
	}
	pin, err := publicSubstratePin(moduleJSON)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if resolvePublic {
		if err := resolvePublicSubstratePin(pin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

func environmentWith(values map[string]string) []string {
	environment := make([]string, 0, len(os.Environ())+len(values))
	for _, entry := range os.Environ() {
		key, _, found := strings.Cut(entry, "=")
		if _, replaced := values[key]; !found || !replaced {
			environment = append(environment, entry)
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		environment = append(environment, key+"="+values[key])
	}
	return environment
}

func verifyPublicSubstratePin(moduleJSON []byte) error {
	_, err := publicSubstratePin(moduleJSON)
	return err
}

func publicSubstratePin(moduleJSON []byte) (moduleVersion, error) {
	var module moduleEditJSON
	if err := json.Unmarshal(moduleJSON, &module); err != nil {
		return moduleVersion{}, fmt.Errorf("decode release module graph: %w", err)
	}

	for _, replacement := range module.Replace {
		if replacement.New.Version == "" {
			return moduleVersion{}, fmt.Errorf("release dependencies must not use local filesystem replacements")
		}
	}

	requiredVersions := make([]string, 0, 1)
	for _, requirement := range module.Require {
		if requirement.Path == upstreamSubstrateModule {
			requiredVersions = append(requiredVersions, requirement.Version)
		}
	}
	if len(requiredVersions) != 1 {
		return moduleVersion{}, fmt.Errorf("release requires exactly one %s dependency", upstreamSubstrateModule)
	}

	replacements := make([]moduleVersion, 0, 1)
	for _, replacement := range module.Replace {
		if replacement.Old.Path == upstreamSubstrateModule &&
			(replacement.Old.Version == "" || replacement.Old.Version == requiredVersions[0]) {
			replacements = append(replacements, replacement.New)
		}
	}
	if len(replacements) > 1 {
		return moduleVersion{}, fmt.Errorf("release requires at most one Substrate replacement")
	}

	if len(replacements) == 0 {
		if !isImmutablePublicVersion(requiredVersions[0]) {
			return moduleVersion{}, fmt.Errorf("release is blocked until ExternalSlot Substrate has an immutable public module version")
		}
		return moduleVersion{Path: upstreamSubstrateModule, Version: requiredVersions[0]}, nil
	}

	replacement := replacements[0]
	if replacement.Path != publicSubstrateFork {
		return moduleVersion{}, fmt.Errorf("release accepts only the exact public %s replacement", publicSubstrateFork)
	}
	if !isImmutablePublicVersion(replacement.Version) {
		return moduleVersion{}, fmt.Errorf("public Substrate replacement must use one immutable module version")
	}
	return replacement, nil
}

func isImmutablePublicVersion(version string) bool {
	return version != "v0.0.0" &&
		version != "v0.0.0-00010101000000-000000000000" &&
		immutableModuleVersion.MatchString(version)
}

type moduleDownloadJSON struct {
	Path     string `json:"Path"`
	Version  string `json:"Version"`
	Sum      string `json:"Sum"`
	GoModSum string `json:"GoModSum"`
	Error    string `json:"Error"`
}

func resolvePublicSubstratePin(pin moduleVersion) error {
	command := exec.Command("go", "mod", "download", "-json", pin.Path+"@"+pin.Version)
	command.Env = environmentWith(map[string]string{
		"GOFLAGS":   "-mod=readonly",
		"GONOPROXY": "",
		"GONOSUMDB": "",
		"GOPRIVATE": "",
		"GOPROXY":   "https://proxy.golang.org",
		"GOSUMDB":   "sum.golang.org",
		"GOWORK":    "off",
	})
	downloadJSON, commandErr := command.Output()
	goSum, readErr := os.ReadFile("go.sum")
	if commandErr != nil || readErr != nil {
		return fmt.Errorf("public Substrate pin cannot be resolved with committed checksums")
	}
	if err := verifyPublicDownload(pin, downloadJSON, goSum); err != nil {
		return err
	}
	return nil
}

func verifyPublicDownload(pin moduleVersion, downloadJSON, goSum []byte) error {
	var downloaded moduleDownloadJSON
	if err := json.Unmarshal(downloadJSON, &downloaded); err != nil || downloaded.Error != "" {
		return fmt.Errorf("public Substrate pin cannot be resolved through proxy.golang.org")
	}
	if downloaded.Path != pin.Path || downloaded.Version != pin.Version ||
		!strings.HasPrefix(downloaded.Sum, "h1:") || !strings.HasPrefix(downloaded.GoModSum, "h1:") {
		return fmt.Errorf("public Substrate download evidence does not match the immutable pin")
	}

	wantModule := pin.Path + " " + pin.Version + " " + downloaded.Sum
	wantGoMod := pin.Path + " " + pin.Version + "/go.mod " + downloaded.GoModSum
	foundModule := false
	foundGoMod := false
	scanner := bufio.NewScanner(bytes.NewReader(goSum))
	for scanner.Scan() {
		switch scanner.Text() {
		case wantModule:
			foundModule = true
		case wantGoMod:
			foundGoMod = true
		}
	}
	if err := scanner.Err(); err != nil || !foundModule || !foundGoMod {
		return fmt.Errorf("public Substrate pin is missing exact committed go.sum checksums")
	}
	return nil
}
