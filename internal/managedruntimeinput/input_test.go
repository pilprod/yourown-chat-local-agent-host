package managedruntimeinput

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadDirectoryAcceptsExactOwnerOnlyContract(t *testing.T) {
	directory := t.TempDir()
	writeInputFile(t, directory, ConfigFileName, `{"version":"v2"}`)
	writeInputFile(t, directory, AgentCardFileName, `{"name":"agent"}`)
	writeInputFile(t, directory, ActivationFileName, "sha256:"+strings.Repeat("a", 64))
	writeInputFile(t, directory, TransportFileName, strings.Repeat("b", 64))
	input, err := ReadDirectory(directory)
	if err != nil {
		t.Fatal(err)
	}
	if string(input.ConfigJSON) != `{"version":"v2"}` || string(input.AgentCardJSON) != `{"name":"agent"}` || input.Activation != "sha256:"+strings.Repeat("a", 64) || input.TransportToken != strings.Repeat("b", 64) {
		t.Fatalf("mounted input = %v", input)
	}
	if _, err := json.Marshal(input); err == nil {
		t.Fatal("mounted input allowed JSON serialization")
	}
}

func TestConsumeDirectoriesRemovesTransportAuthorityBeforeReturn(t *testing.T) {
	directory := t.TempDir()
	secretDirectory := t.TempDir()
	writeInputFile(t, directory, ConfigFileName, `{"version":"v2"}`)
	writeInputFile(t, directory, AgentCardFileName, `{"name":"agent"}`)
	writeInputFile(t, directory, ActivationFileName, "sha256:"+strings.Repeat("a", 64))
	writeInputFile(t, secretDirectory, TransportFileName, strings.Repeat("b", 64))
	input, err := ConsumeDirectories(directory, secretDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if input.TransportToken != strings.Repeat("b", 64) {
		t.Fatal("ConsumeDirectories returned the wrong transport token")
	}
	if _, err := os.Lstat(filepath.Join(secretDirectory, TransportFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transport token file remains after consume: %v", err)
	}
	if _, err := ConsumeDirectories(directory, secretDirectory); !errors.Is(err, ErrInput) {
		t.Fatalf("repeated ConsumeDirectories error = %v, want ErrInput", err)
	}
}

func TestReadDirectoryRejectsUnsafeFilesAndValues(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, string)
	}{
		{name: "relative directory", mutate: func(t *testing.T, directory string) {
			if _, err := ReadDirectory(filepath.Base(directory)); !errors.Is(err, ErrInput) {
				t.Fatalf("relative ReadDirectory error = %v", err)
			}
		}},
		{name: "missing file", mutate: func(t *testing.T, directory string) { _ = os.Remove(filepath.Join(directory, ConfigFileName)) }},
		{name: "group readable", mutate: func(t *testing.T, directory string) { _ = os.Chmod(filepath.Join(directory, ConfigFileName), 0o640) }},
		{name: "symlink", mutate: func(t *testing.T, directory string) {
			path := filepath.Join(directory, ConfigFileName)
			_ = os.Remove(path)
			if err := os.Symlink(filepath.Join(directory, AgentCardFileName), path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "newline token", mutate: func(t *testing.T, directory string) {
			writeInputFile(t, directory, TransportFileName, strings.Repeat("b", 64)+"\n")
		}},
		{name: "unfenced activation", mutate: func(t *testing.T, directory string) {
			writeInputFile(t, directory, ActivationFileName, strings.Repeat("a", 64))
		}},
		{name: "oversized config", mutate: func(t *testing.T, directory string) {
			writeInputFile(t, directory, ConfigFileName, strings.Repeat("x", maximumConfigBytes+1))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			writeInputFile(t, directory, ConfigFileName, `{"version":"v2"}`)
			writeInputFile(t, directory, AgentCardFileName, `{"name":"agent"}`)
			writeInputFile(t, directory, ActivationFileName, "sha256:"+strings.Repeat("a", 64))
			writeInputFile(t, directory, TransportFileName, strings.Repeat("b", 64))
			test.mutate(t, directory)
			if test.name == "relative directory" {
				return
			}
			if _, err := ReadDirectory(directory); !errors.Is(err, ErrInput) {
				t.Fatalf("ReadDirectory error = %v, want ErrInput", err)
			}
		})
	}
}

func writeInputFile(t *testing.T, directory, name, content string) {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
}
