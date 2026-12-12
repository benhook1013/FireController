// Package reviewruntime loads private operator-selected local review capabilities.
package reviewruntime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

const maxCatalogBytes = 64 << 10
const maxCredentialBytes = 4096
const maxCredentialTokenBytes = 256

// Catalog is a loaded private operator configuration. Its String method and
// JSON representation omit all paths and credentials.
type Catalog struct {
	Version      int                  `json:"version"`
	Capabilities []OperatorCapability `json:"capabilities"`
}

func (c Catalog) String() string {
	return fmt.Sprintf("Catalog{version:%d capabilities:%d}", c.Version, len(c.Capabilities))
}

func (c Catalog) GoString() string { return c.String() }

// HostedSettings binds the private provider actor and its progress source.
// ProviderLogin is display data; the stable actor ID supplies identity.
type HostedSettings struct {
	ProviderActorID int64  `json:"provider_actor_id"`
	ProviderLogin   string `json:"provider_login"`
	ProgressMode    string `json:"progress_mode"`
	ProgressAppID   int64  `json:"progress_app_id"`
}

func (HostedSettings) String() string     { return "HostedSettings{private}" }
func (h HostedSettings) GoString() string { return h.String() }

func validHostedSettings(settings *HostedSettings) bool {
	if settings == nil || settings.ProviderActorID <= 0 || len(settings.ProviderLogin) > 100 || !asciiName(strings.TrimSuffix(settings.ProviderLogin, "[bot]"), 100, "_-", false) {
		return false
	}
	return settings.ProgressMode == "commit_status" && settings.ProgressAppID == 0 || settings.ProgressMode == "check_run" && settings.ProgressAppID > 0
}

// OperatorCapability describes one operator-owned local adapter capability.
// The credential is accessible only through GitHubCredential; private paths are
// omitted when this value is logged or marshaled.
type OperatorCapability struct {
	ID                         string            `json:"id"`
	Account                    string            `json:"account"`
	Organization               string            `json:"organization"`
	Channels                   []string          `json:"channels"`
	GitExecutable              string            `json:"-"`
	CLIExecutable              string            `json:"-"`
	CLIAllowanceTimeoutSeconds int               `json:"-"`
	AuthenticationEnvironment  map[string]string `json:"-"`
	Fingerprint                string            `json:"fingerprint"`
	Hosted                     *HostedSettings   `json:"-"`
	// ManagerSelectable lets a project manager bind this capability to a
	// project themselves. It is operator policy, not provider identity, so it
	// is outside the fingerprint and changing it never holds queued work.
	ManagerSelectable  bool                 `json:"-"`
	PublicRepositoryID int64                `json:"-"`
	CLIAccounts        []OperatorCapability `json:"-"`
	githubCredential   string
}

func (c OperatorCapability) String() string           { return fmt.Sprintf("OperatorCapability{id:%q}", c.ID) }
func (c OperatorCapability) GoString() string         { return c.String() }
func (c OperatorCapability) GitHubCredential() string { return c.githubCredential }

type catalogFile struct {
	Version                   int                            `json:"version"`
	Capabilities              []capabilityFile               `json:"capabilities"`
	CLIAuthenticationProfiles []cliAuthenticationProfileFile `json:"cli_authentication_profiles,omitempty"`
}

// Named profiles are private operator configuration, not client profiles or
// provider credentials. They resolve to the same closed process environment as
// an inline capability. No login or provider command runs while loading them.
type cliAuthenticationProfileFile struct {
	ID                        string            `json:"id"`
	PublicRepositoryID        *int64            `json:"public_repository_id,omitempty"`
	Account                   string            `json:"account"`
	Organization              string            `json:"organization"`
	AuthenticationEnvironment map[string]string `json:"authentication_environment"`
}

type capabilityFile struct {
	ID                         string            `json:"id"`
	Account                    string            `json:"account"`
	Organization               string            `json:"organization"`
	Channels                   []string          `json:"channels"`
	GitHubCredentialFile       string            `json:"github_credential_file"`
	GitExecutable              string            `json:"git_executable"`
	CLIExecutable              string            `json:"cli_executable"`
	CLIAllowanceTimeoutSeconds *int              `json:"cli_allowance_timeout_seconds,omitempty"`
	AuthenticationEnvironment  map[string]string `json:"authentication_environment"`
	CLIAuthenticationProfile   string            `json:"cli_authentication_profile,omitempty"`
	CLIProfiles                []string          `json:"cli_profiles,omitempty"`
	Hosted                     *HostedSettings   `json:"hosted,omitempty"`
	ManagerSelectable          bool              `json:"manager_selectable,omitempty"`
}

var allowedAuthenticationEnvironment = map[string]bool{
	"HOME": true, "USERPROFILE": true, "APPDATA": true, "LOCALAPPDATA": true,
	"XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_CACHE_HOME": true,
}

// LoadCatalog reads one explicitly selected private catalog. An empty path
// disables native execution; it never implies a file in the current directory.
func LoadCatalog(path string) (Catalog, error) {
	if path == "" {
		return Catalog{Version: 1, Capabilities: make([]OperatorCapability, 0)}, nil
	}
	data, absolute, err := readPrivateFile(path, maxCatalogBytes)
	if err != nil {
		return Catalog{}, configurationError()
	}
	if strictjson.Validate(data) != nil {
		return Catalog{}, configurationError()
	}
	var file catalogFile
	if strictjson.Decode(data, &file) != nil || file.Version != 1 || file.Capabilities == nil || len(file.Capabilities) > 32 {
		return Catalog{}, configurationError()
	}
	if !requiredNonNullObject(data, "version", "capabilities") {
		return Catalog{}, configurationError()
	}
	if err := validateCapabilityShapes(data, file.Capabilities); err != nil {
		return Catalog{}, configurationError()
	}
	profiles, err := loadCLIAuthenticationProfiles(data, file.CLIAuthenticationProfiles)
	if err != nil {
		return Catalog{}, configurationError()
	}
	result := Catalog{Version: 1, Capabilities: make([]OperatorCapability, 0, len(file.Capabilities))}
	ids := make(map[string]bool, len(file.Capabilities))
	for _, input := range file.Capabilities {
		cliProfiles, err := selectCLIProfiles(&input, profiles)
		if err != nil {
			return Catalog{}, err
		}
		capability, err := loadCapability(input, filepath.Dir(absolute))
		if err != nil || ids[capability.ID] {
			return Catalog{}, configurationError()
		}
		for _, profile := range profiles {
			if capability.Account != profile.Account && overlappingAuthenticationPaths(capability.AuthenticationEnvironment, profile.AuthenticationEnvironment) {
				return Catalog{}, configurationError()
			}
		}
		for _, other := range result.Capabilities {
			if capability.Account != other.Account && overlappingAuthenticationPaths(capability.AuthenticationEnvironment, other.AuthenticationEnvironment) {
				return Catalog{}, configurationError()
			}
		}
		for _, profile := range cliProfiles {
			login := capability
			login.Account = profile.Account
			if profile.PublicRepositoryID != nil {
				login.PublicRepositoryID = *profile.PublicRepositoryID
				login.Organization = profile.Organization
			}
			login.AuthenticationEnvironment = maps.Clone(profile.AuthenticationEnvironment)
			login.Channels = []string{"cli"}
			login.Hosted = nil
			login.CLIAccounts = nil
			login.Fingerprint, err = capabilityFingerprint(login)
			if err != nil {
				return Catalog{}, configurationError()
			}
			capability.CLIAccounts = append(capability.CLIAccounts, login)
		}
		ids[capability.ID] = true
		result.Capabilities = append(result.Capabilities, capability)
	}
	return result, nil
}

// selectCLIProfiles resolves one ordered list for CLI dispatch. If a legacy
// account remains in that list, keep its old base fingerprint and requests.
func selectCLIProfiles(input *capabilityFile, profiles map[string]cliAuthenticationProfileFile) ([]cliAuthenticationProfileFile, error) {
	if input.CLIAuthenticationProfile != "" {
		profile, ok := profiles[input.CLIAuthenticationProfile]
		if !ok || profile.PublicRepositoryID != nil || !slices.Contains(input.Channels, "cli") || input.Account != profile.Account || input.Organization != profile.Organization {
			return nil, configurationError()
		}
		input.AuthenticationEnvironment = profile.AuthenticationEnvironment
		return nil, nil
	}
	if len(input.CLIProfiles) == 0 {
		return nil, nil
	}
	if !slices.Contains(input.Channels, "cli") || len(input.CLIProfiles) > len(profiles) {
		return nil, configurationError()
	}
	selected := make([]cliAuthenticationProfileFile, 0, len(input.CLIProfiles))
	seen := make(map[string]bool, len(input.CLIProfiles))
	for _, id := range input.CLIProfiles {
		profile, ok := profiles[id]
		if !ok || seen[profile.Account] ||
			profile.PublicRepositoryID == nil && profile.Organization != input.Organization ||
			profile.PublicRepositoryID != nil && (len(selected) == 0 || profile.Account == input.Account) {
			return nil, configurationError()
		}
		seen[profile.Account] = true
		selected = append(selected, profile)
	}
	if input.Account == "" {
		if slices.Contains(input.Channels, "hosted") {
			return nil, configurationError()
		}
		input.Account = selected[0].Account
	}
	for _, profile := range selected {
		if profile.Account == input.Account {
			input.AuthenticationEnvironment = profile.AuthenticationEnvironment
			return selected, nil
		}
	}

	// A combined capability can keep the Hosted/legacy base identity even
	// when that account is no longer selectable for CLI. A matching named
	// profile may remain in the catalog without being in the CLI list.
	for _, profile := range profiles {
		if profile.PublicRepositoryID == nil && profile.Account == input.Account && profile.Organization == input.Organization {
			if input.AuthenticationEnvironment != nil {
				return nil, configurationError()
			}
			input.AuthenticationEnvironment = profile.AuthenticationEnvironment
		}
	}
	return selected, nil
}

func validateCapabilityShapes(data []byte, capabilities []capabilityFile) error {
	var root map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil || root == nil {
		return errors.New("shape")
	}
	var rawCaps []json.RawMessage
	if json.Unmarshal(root["capabilities"], &rawCaps) != nil || len(rawCaps) != len(capabilities) {
		return errors.New("shape")
	}
	for _, raw := range rawCaps {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || fields == nil {
			return errors.New("shape")
		}
		for _, name := range []string{"id", "organization", "channels", "git_executable"} {
			if !nonNull(fields, name) {
				return errors.New("shape")
			}
		}
		for _, name := range []string{"account", "github_credential_file", "cli_executable", "authentication_environment", "cli_authentication_profile", "cli_profiles", "hosted", "cli_allowance_timeout_seconds", "manager_selectable"} {
			if value, ok := fields[name]; ok && isNull(value) {
				return errors.New("shape")
			}
		}
		if rawProfile, ok := fields["cli_authentication_profile"]; ok {
			var id string
			_, inline := fields["authentication_environment"]
			if json.Unmarshal(rawProfile, &id) != nil || !validIdentifier(id) || inline {
				return errors.New("shape")
			}
		}
		if rawProfiles, ok := fields["cli_profiles"]; ok {
			var ids []string
			_, inline := fields["authentication_environment"]
			_, legacy := fields["cli_authentication_profile"]
			if inline || legacy || json.Unmarshal(rawProfiles, &ids) != nil || len(ids) == 0 {
				return errors.New("shape")
			}
			for _, id := range ids {
				if !validIdentifier(id) {
					return errors.New("shape")
				}
			}
		}
		if rawHosted, ok := fields["hosted"]; ok {
			if !requiredNonNullObject(rawHosted, "provider_actor_id", "provider_login", "progress_mode") {
				return errors.New("shape")
			}
			var hosted map[string]json.RawMessage
			if json.Unmarshal(rawHosted, &hosted) != nil {
				return errors.New("shape")
			}
			if value, ok := hosted["progress_app_id"]; ok && isNull(value) {
				return errors.New("shape")
			}
		}
		if rawEnv, ok := fields["authentication_environment"]; ok {
			var environment map[string]json.RawMessage
			if json.Unmarshal(rawEnv, &environment) != nil || environment == nil {
				return errors.New("shape")
			}
			for _, value := range environment {
				if isNull(value) {
					return errors.New("shape")
				}
			}
		}
	}
	return nil
}

func loadCLIAuthenticationProfiles(data []byte, inputs []cliAuthenticationProfileFile) (map[string]cliAuthenticationProfileFile, error) {
	var root map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil || len(inputs) > 32 {
		return nil, configurationError()
	}
	if raw, present := root["cli_authentication_profiles"]; present && (isNull(raw) || inputs == nil) {
		return nil, configurationError()
	}
	var rawProfiles []map[string]json.RawMessage
	if len(inputs) != 0 && (json.Unmarshal(root["cli_authentication_profiles"], &rawProfiles) != nil || len(rawProfiles) != len(inputs)) {
		return nil, configurationError()
	}
	profiles := make(map[string]cliAuthenticationProfileFile, len(inputs))
	for i, profile := range inputs {
		if raw, ok := rawProfiles[i]["public_repository_id"]; ok && (isNull(raw) || profile.PublicRepositoryID == nil || *profile.PublicRepositoryID <= 0) {
			return nil, configurationError()
		}
		if !validIdentifier(profile.ID) || !validIdentifier(profile.Account) || !validOrganization(profile.Organization) || len(profile.AuthenticationEnvironment) > 7 || profile.AuthenticationEnvironment["HOME"] == "" && profile.AuthenticationEnvironment["USERPROFILE"] == "" {
			return nil, configurationError()
		}
		if _, duplicate := profiles[profile.ID]; duplicate {
			return nil, configurationError()
		}
		for key, value := range profile.AuthenticationEnvironment {
			if !allowedAuthenticationEnvironment[key] || !validAbsolutePath(value) {
				return nil, configurationError()
			}
		}
		for _, other := range profiles {
			if profile.Account != other.Account && overlappingAuthenticationPaths(profile.AuthenticationEnvironment, other.AuthenticationEnvironment) {
				return nil, configurationError()
			}
		}
		profiles[profile.ID] = profile
	}
	return profiles, nil
}

// Check the configured paths without opening authentication files or following
// symlinks. Filesystem/mount aliases still require operator verification.
func overlappingAuthenticationPaths(first, second map[string]string) bool {
	for _, a := range first {
		for _, b := range second {
			a, b = filepath.Clean(a), filepath.Clean(b)
			for _, pair := range [][2]string{{a, b}, {b, a}} {
				relative, err := filepath.Rel(pair[0], pair[1])
				if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative) {
					return true
				}
			}
		}
	}
	return false
}

func loadCapability(input capabilityFile, catalogDirectory string) (OperatorCapability, error) {
	var empty OperatorCapability
	if !validIdentifier(input.ID) || !validIdentifier(input.Account) || !validOrganization(input.Organization) || len(input.Channels) < 1 || len(input.Channels) > 2 || !validExecutable(input.GitExecutable) || len(input.AuthenticationEnvironment) > 7 {
		return empty, configurationError()
	}
	channels := append([]string(nil), input.Channels...)
	seen := make(map[string]bool, len(channels))
	for _, channel := range channels {
		if channel != "cli" && channel != "hosted" || seen[channel] {
			return empty, configurationError()
		}
		seen[channel] = true
	}
	sort.Strings(channels)
	if seen["hosted"] && !validHostedSettings(input.Hosted) || !seen["hosted"] && input.Hosted != nil {
		return empty, configurationError()
	}
	if seen["cli"] && !validExecutable(input.CLIExecutable) || !seen["cli"] && input.CLIExecutable != "" && !validExecutable(input.CLIExecutable) {
		return empty, configurationError()
	}
	timeoutSeconds := 0
	if input.CLIAllowanceTimeoutSeconds != nil {
		if !seen["cli"] || *input.CLIAllowanceTimeoutSeconds < 1 || *input.CLIAllowanceTimeoutSeconds > 60 {
			return empty, configurationError()
		}
		if *input.CLIAllowanceTimeoutSeconds != 60 {
			timeoutSeconds = *input.CLIAllowanceTimeoutSeconds
		}
	}
	environment := make(map[string]string, len(input.AuthenticationEnvironment))
	for key, value := range input.AuthenticationEnvironment {
		if !allowedAuthenticationEnvironment[key] || !validAbsolutePath(value) {
			return empty, configurationError()
		}
		environment[key] = value
	}
	token := ""
	if input.GitHubCredentialFile != "" {
		credentialReference := input.GitHubCredentialFile
		if !filepath.IsAbs(credentialReference) {
			credentialReference = filepath.Join(catalogDirectory, credentialReference)
		}
		credentialReference = filepath.Clean(credentialReference)
		var err error
		token, err = readCredential(credentialReference)
		if err != nil || token == "" {
			return empty, configurationError()
		}
	} else if seen["hosted"] {
		return empty, configurationError()
	}
	if len(token) > maxCredentialTokenBytes || containsWhitespaceOrControl(token) {
		return empty, configurationError()
	}
	capability := OperatorCapability{ID: input.ID, Account: input.Account, Organization: input.Organization, Channels: channels, GitExecutable: input.GitExecutable, CLIExecutable: input.CLIExecutable, CLIAllowanceTimeoutSeconds: timeoutSeconds, AuthenticationEnvironment: environment, ManagerSelectable: input.ManagerSelectable, githubCredential: token}
	if input.Hosted != nil {
		owned := *input.Hosted
		capability.Hosted = &owned
	}
	fingerprint, err := capabilityFingerprint(capability)
	if err != nil {
		return empty, configurationError()
	}
	capability.Fingerprint = fingerprint
	return capability, nil
}

func capabilityFingerprint(capability OperatorCapability) (string, error) {
	tokenHash := sha256.Sum256([]byte(capability.githubCredential))
	canonical := struct {
		ID                         string            `json:"id"`
		Account                    string            `json:"account"`
		Organization               string            `json:"organization"`
		Channels                   []string          `json:"channels"`
		GitExecutable              string            `json:"git_executable"`
		CLIExecutable              string            `json:"cli_executable"`
		AuthenticationEnvironment  map[string]string `json:"authentication_environment"`
		CredentialSHA256           string            `json:"credential_sha256"`
		Hosted                     *HostedSettings   `json:"hosted,omitempty"`
		CLIAllowanceTimeoutSeconds int               `json:"cli_allowance_timeout_seconds,omitempty"`
		PublicRepositoryID         int64             `json:"public_repository_id,omitempty"`
	}{capability.ID, capability.Account, capability.Organization, capability.Channels, capability.GitExecutable, capability.CLIExecutable, capability.AuthenticationEnvironment, hex.EncodeToString(tokenHash[:]), capability.Hosted, capability.CLIAllowanceTimeoutSeconds, capability.PublicRepositoryID}
	data, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func readPrivateFile(path string, limit int64) ([]byte, string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}
	before, err := os.Lstat(absolute)
	if err != nil {
		return nil, "", err
	}
	if !privateRegular(before) {
		return nil, "", errors.New("file")
	}
	if before.Size() > limit {
		return nil, "", errors.New("large")
	}
	file, err := os.Open(absolute)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	after, err := file.Stat()
	if err != nil {
		return nil, "", err
	}
	if !privateRegular(after) || !os.SameFile(before, after) {
		return nil, "", errors.New("file")
	}
	pathAfter, err := os.Lstat(absolute)
	if err != nil {
		return nil, "", err
	}
	if !privateRegular(pathAfter) || !os.SameFile(before, pathAfter) {
		return nil, "", errors.New("file")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > limit {
		return nil, "", errors.New("large")
	}
	afterRead, err := file.Stat()
	if err != nil {
		return nil, "", err
	}
	if !privateRegular(afterRead) || !os.SameFile(before, afterRead) || afterRead.Size() > limit {
		return nil, "", errors.New("file")
	}
	return data, absolute, nil
}

func readCredential(path string) (string, error) {
	data, _, err := readPrivateFile(path, maxCredentialBytes)
	if err != nil || !utf8.Valid(data) {
		return "", errors.New("credential")
	}
	token := strings.TrimSpace(string(data))
	if token == "" || len(token) > maxCredentialTokenBytes || containsWhitespaceOrControl(token) {
		return "", errors.New("credential")
	}
	return token, nil
}

func privateRegular(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 && (runtime.GOOS == "windows" || info.Mode().Perm()&0o077 == 0)
}
func validIdentifier(value string) bool   { return asciiName(value, 128, "_-", false) }
func validOrganization(value string) bool { return asciiName(value, 100, "._-", true) }
func asciiName(value string, max int, extra string, dotOnlyInvalid bool) bool {
	if len(value) < 1 || len(value) > max || !utf8.ValidString(value) {
		return false
	}
	onlyDots := true
	for _, b := range []byte(value) {
		if b != '.' {
			onlyDots = false
		}
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.ContainsRune(extra, rune(b))) {
			return false
		}
	}
	return !dotOnlyInvalid || !onlyDots
}
func validExecutable(value string) bool {
	return value != "" && len(value) <= 4096 && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}
func validAbsolutePath(value string) bool {
	return value != "" && len(value) <= 4096 && utf8.ValidString(value) && !strings.ContainsRune(value, 0) && filepath.IsAbs(value)
}
func containsWhitespaceOrControl(value string) bool {
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func requiredNonNullObject(data []byte, names ...string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return false
	}
	for _, name := range names {
		if !nonNull(fields, name) {
			return false
		}
	}
	return true
}
func nonNull(fields map[string]json.RawMessage, name string) bool {
	value, ok := fields[name]
	return ok && !isNull(value)
}
func isNull(raw json.RawMessage) bool { return strings.TrimSpace(string(raw)) == "null" }

func configurationError() error {
	return core.Fail("configuration_invalid", "The private review runtime catalog is invalid or unavailable.", 500)
}
