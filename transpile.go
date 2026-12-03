// Package transpile converts the supported cloud-config subset to Butane.
package transpile

import (
	"fmt"
	"path"
	"sort"
	"strings"

	butane "github.com/coreos/ignition/v2/butane/config"
	butanecommon "github.com/coreos/ignition/v2/butane/config/common"
	schema "github.com/coreos/ignition/v2/butane/config/flatcar/v1_1"
	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/lexer"
	"github.com/goccy/go-yaml/parser"
	"github.com/goccy/go-yaml/token"
)

const (
	variant = "flatcar"
	version = "1.1.0"
)

// ValidationProblem describes one invalid or unsupported cloud-config value.
type ValidationProblem struct {
	Path    string
	Message string
	Line    int
	Column  int
}

// ValidationErrors contains all problems found while validating a cloud-config.
type ValidationErrors []ValidationProblem

func (e ValidationErrors) Error() string {
	messages := make([]string, len(e))
	for i, problem := range e {
		if problem.Line > 0 {
			messages[i] = fmt.Sprintf("[%d:%d] %s: %s", problem.Line, problem.Column, problem.Path, problem.Message)
		} else {
			messages[i] = fmt.Sprintf("%s: %s", problem.Path, problem.Message)
		}
	}
	return strings.Join(messages, "\n")
}

// Transpile converts one cloud-config document into a Flatcar Butane config.
func Transpile(input []byte) ([]byte, error) {
	if err := validateCloudConfigHeader(input); err != nil {
		return nil, fmt.Errorf("validating cloud config header: %w", err)
	}

	file, err := parser.ParseBytes(input, 0)
	if err != nil {
		return nil, fmt.Errorf("parse cloud-config: %s", yaml.FormatError(err, false, true))
	}
	if len(file.Docs) > 1 {
		return nil, fmt.Errorf("cloud-config must contain exactly one YAML document")
	}
	if err := rejectYAMLReferences(input); err != nil {
		return nil, err
	}

	var document map[string]any
	if len(file.Docs) == 0 {
		document = map[string]any{}
	} else if err := yaml.Unmarshal(input, &document); err != nil {
		return nil, fmt.Errorf("decode cloud-config: %s", yaml.FormatError(err, false, true))
	}

	var problems ValidationErrors
	for _, key := range sortedKeys(document) {
		switch key {
		case "users", "ntp", "write_files", "bootcmd", "runcmd", "disk_setup", "fs_setup", "mounts":
		default:
			problems = append(problems, problem(file, key, "unsupported field"))
		}
	}

	users, userProblems := parseUsers(document, file)
	problems = append(problems, userProblems...)

	ntpFiles, ntpProblems := parseNTP(document, file)
	problems = append(problems, ntpProblems...)

	commandFiles, commandUnits, commandProblems := parseCommands(document, file)
	problems = append(problems, commandProblems...)

	generatedFiles := append(append(users.Files, ntpFiles...), commandFiles...)
	writtenFiles, fileProblems := parseWriteFiles(document, file, generatedFiles)
	problems = append(problems, fileProblems...)

	disks, diskProblems := parseDiskSetup(document, file)
	problems = append(problems, diskProblems...)

	filesystems, fsProblems := parseFSSetup(document, file)
	problems = append(problems, fsProblems...)

	// cloud-init applies users and ntp after mounting, so a mount must not
	// hide what they create. write_files runs before mounts in both.
	var provisioned []string
	for _, user := range users.Users {
		home := "/home/" + user.Name
		if user.HomeDir != nil {
			home = *user.HomeDir
		}

		provisioned = append(provisioned, home)
		if len(user.SSHAuthorizedKeys) > 0 {
			// Flatcar Ignition writes keys here before the mount units run.
			provisioned = append(provisioned, path.Join(home, ".ssh", "authorized_keys.d", "flatcar-ignition"))
		}
	}

	for _, generated := range generatedFiles {
		provisioned = append(provisioned, generated.Path)
	}

	mountUnits, mountProblems := parseMounts(document, file, provisioned)
	problems = append(problems, mountProblems...)

	if len(problems) > 0 {
		return nil, problems
	}

	config := schema.Config{Variant: variant, Version: version}
	config.Passwd.Groups = users.Groups
	config.Passwd.Users = users.Users
	config.Storage.Disks = disks
	config.Storage.Files = append(generatedFiles, writtenFiles...)
	config.Storage.Filesystems = filesystems
	config.Systemd.Units = append(commandUnits, mountUnits...)

	out, err := yaml.MarshalWithOptions(config, yaml.OmitZero(), yaml.Indent(2), yaml.IndentSequence(true))
	if err != nil {
		return nil, fmt.Errorf("encode Butane config: %w", err)
	}
	if _, _, err := butane.TranslateBytes(out, butanecommon.TranslateBytesOptions{}); err != nil {
		return nil, fmt.Errorf("validate generated Butane config: %w", err)
	}
	return out, nil
}

func validateCloudConfigHeader(input []byte) error {
	firstLine, _, _ := strings.Cut(string(input), "\n")
	switch strings.TrimSpace(firstLine) {
	case "## template: jinja":
		return fmt.Errorf("Jinja templates are unsupported; render the template before transpiling")
	case "#cloud-config":
		return nil
	default:
		return fmt.Errorf("missing #cloud-config header")
	}
}

func rejectYAMLReferences(input []byte) error {
	for _, tok := range lexer.Tokenize(string(input)) {
		if tok.Type == token.AnchorType || tok.Type == token.AliasType || tok.Type == token.MergeKeyType {
			return fmt.Errorf("[%d:%d] YAML aliases and anchors are unsupported", tok.Position.Line, tok.Position.Column)
		}
	}
	return nil
}

func sortedKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func problem(file *ast.File, path, message string) ValidationProblem {
	problem := ValidationProblem{Path: path, Message: message}
	locationPath := path
	for locationPath != "" {
		yamlPath, err := yaml.PathString("$." + locationPath)
		if err == nil {
			if node, err := yamlPath.FilterFile(file); err == nil && node.GetToken() != nil {
				pos := node.GetToken().Position
				problem.Line = pos.Line
				problem.Column = pos.Column
				return problem
			}
		}
		separator := strings.LastIndex(locationPath, ".")
		if separator == -1 {
			break
		}
		locationPath = locationPath[:separator]
	}
	return problem
}
