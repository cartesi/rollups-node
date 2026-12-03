// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

// The config package manages the node configuration, which comes from environment variables.
// The sub-package generate specifies these environment variables.
package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cartesi/rollups-node/internal/httpclient"
	"github.com/cartesi/rollups-node/internal/model"

	"github.com/ethereum/go-ethereum/common"
)

// Redacted is a wrapper that redacts a given field from the logs.
type Redacted[T any] struct {
	Value T
}

func (r Redacted[T]) String() string {
	return "[REDACTED]"
}

// Format redacts verbs dispatched to fmt.Formatter, including numeric verbs and
// %#v. Pointer verbs and reflection through unexported enclosing fields can
// bypass this method; the wrapper does not make its exported Value inaccessible.
func (r Redacted[T]) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprint(state, r.String())
}

// MarshalJSON prevents exported values from leaking through JSON diagnostics.
func (r Redacted[T]) MarshalJSON() ([]byte, error) {
	return []byte(`"[REDACTED]"`), nil
}

// LogValue protects both text and structured slog handlers.
func (r Redacted[T]) LogValue() slog.Value {
	return slog.StringValue(r.String())
}

// SafeURL wraps *url.URL with a safe String() that only shows scheme://host.
// Use Raw() to get the full URL string for dialing or connecting.
type SafeURL struct {
	url *url.URL
}

// NewSafeURL creates a SafeURL from a *url.URL. A nil input produces a zero-value SafeURL.
func NewSafeURL(u *url.URL) SafeURL {
	return SafeURL{url: u}
}

// String returns the redacted form "scheme://host", hiding paths, query parameters,
// and userinfo that may contain API keys or passwords.
func (u SafeURL) String() string {
	if u.url == nil || u.url.Scheme == "" || u.url.Host == "" {
		return "[REDACTED]"
	}
	return fmt.Sprintf("%s://%s", u.url.Scheme, u.url.Host)
}

// LogValue implements slog.LogValuer so structured logging automatically redacts.
func (u SafeURL) LogValue() slog.Value {
	return slog.StringValue(u.String())
}

// Raw returns the full, unredacted URL string for dialing or connecting.
// Returns an empty string for a zero-value SafeURL.
func (u SafeURL) Raw() string {
	if u.url == nil {
		return ""
	}
	return u.url.String()
}

// Scheme returns the URL scheme (e.g. "https", "postgres").
func (u SafeURL) Scheme() string {
	if u.url == nil {
		return ""
	}
	return u.url.Scheme
}

// Host returns the URL host (including port if present).
func (u SafeURL) Host() string {
	if u.url == nil {
		return ""
	}
	return u.url.Host
}

type (
	URL            = SafeURL
	Duration       = time.Duration
	LogLevel       = slog.Level
	DefaultBlock   = model.DefaultBlock
	RedactedString = Redacted[string]
	RedactedUint   = Redacted[uint32]
	Address        = common.Address
)

// ------------------------------------------------------------------------------------------------
// Auth Kind
// ------------------------------------------------------------------------------------------------

type AuthKind uint8

const (
	AuthKindPrivateKeyVar AuthKind = iota
	AuthKindPrivateKeyFile
	AuthKindMnemonicVar
	AuthKindMnemonicFile
	AuthKindAWS
)

// ------------------------------------------------------------------------------------------------
// JSON-RPC Machine log level
// ------------------------------------------------------------------------------------------------

// MachineLogLevel represents the verbosity level for machine logs
type MachineLogLevel string

const (
	MachineLogLevelTrace MachineLogLevel = "trace"
	MachineLogLevelDebug MachineLogLevel = "debug"
	MachineLogLevelInfo  MachineLogLevel = "info"
	MachineLogLevelWarn  MachineLogLevel = "warn"
	MachineLogLevelError MachineLogLevel = "error"
	MachineLogLevelFatal MachineLogLevel = "fatal"
)

// ------------------------------------------------------------------------------------------------
// Parsing functions
// ------------------------------------------------------------------------------------------------

func ToUint64FromString(s string) (uint64, error) {
	value, err := strconv.ParseUint(s, 10, 64)
	return value, err
}

func ToUint64FromDecimalOrHexString(s string) (uint64, error) {
	if len(s) >= 2 && (strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X")) {
		return strconv.ParseUint(s[2:], 16, 64)
	}
	return ToUint64FromString(s)
}

func AsHexString(s string) (string, error) {
	val, err := ToUint64FromDecimalOrHexString(s)
	if err != nil {
		return "", fmt.Errorf("invalid index '%s': expected decimal or hex value: %w", s, err)
	}
	return fmt.Sprintf("0x%x", val), nil
}

func ToIndexFromString(indexString string) (uint64, error) {
	if len(indexString) < 3 || (!strings.HasPrefix(indexString, "0x") && !strings.HasPrefix(indexString, "0X")) {
		return 0, errors.New("expected hex encoded value")
	}
	str := indexString[2:]
	index, err := strconv.ParseUint(str, 16, 64)
	if err != nil {
		return 0, err
	}
	return index, nil
}

func ToStringFromString(s string) (string, error) {
	return s, nil
}

func ToDurationFromSeconds(s string) (time.Duration, error) {
	return time.ParseDuration(s + "s")
}

func ToLogLevelFromString(s string) (LogLevel, error) {
	var m = map[string]LogLevel{
		"debug": slog.LevelDebug,
		"info":  slog.LevelInfo, //nolint:goconst // Stable config keyword also appears in generated defaults.
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
	}
	if v, ok := m[s]; ok {
		return v, nil
	} else {
		var zeroValue LogLevel
		return zeroValue, fmt.Errorf("invalid log level '%s'", s)
	}
}

func ToMachineLogLevelFromString(s string) (MachineLogLevel, error) {
	var m = map[string]MachineLogLevel{
		string(MachineLogLevelTrace): MachineLogLevelTrace,
		string(MachineLogLevelDebug): MachineLogLevelDebug,
		string(MachineLogLevelInfo):  MachineLogLevelInfo,
		string(MachineLogLevelWarn):  MachineLogLevelWarn,
		string(MachineLogLevelError): MachineLogLevelError,
		string(MachineLogLevelFatal): MachineLogLevelFatal,
	}
	if v, ok := m[s]; ok {
		return v, nil
	}
	return "", fmt.Errorf("invalid remote machine log level")
}

func ToAddressFromString(s string) (Address, error) {
	if len(s) < 3 || (!strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X")) {
		return Address{}, fmt.Errorf("invalid address '%s'", s)
	}
	s = s[2:]
	b, err := hex.DecodeString(s)
	if err != nil {
		return Address{}, err
	}
	return common.BytesToAddress(b), nil
}

func ToHashFromString(s string) (common.Hash, error) {
	// Require exactly 32 bytes: common.BytesToHash would silently left-pad
	// short input and keep only the last 32 bytes of long input, turning a
	// typo'd hash parameter into an empty query result instead of an error.
	if len(s) < 3 || (!strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X")) {
		return common.Hash{}, fmt.Errorf("invalid hash '%s'", s)
	}
	s = s[2:]
	b, err := hex.DecodeString(s)
	if err != nil {
		return common.Hash{}, err
	}
	if len(b) != common.HashLength {
		return common.Hash{}, fmt.Errorf("invalid hash '0x%s': must be %d bytes, got %d", s, common.HashLength, len(b))
	}
	return common.BytesToHash(b), nil
}

func ToApplicationNameFromString(s string) (string, error) {
	if s == "" {
		return "", fmt.Errorf("application name cannot be empty")
	}
	// The CLI reads an argument that starts with 0x or 0X as an application
	// address, so it cannot name such an application. The database has the
	// same rule: application_name_address_prefix_check.
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return "", fmt.Errorf("invalid application name '%s': must not start with 0x or 0X, the prefix of an application address", s)
	}
	validNamePattern := regexp.MustCompile(`^[a-z0-9_-]+$`)
	if !validNamePattern.MatchString(s) {
		return "", fmt.Errorf("invalid application name '%s': must contain only lowercase letters, numbers, underscores, and hyphens", s)
	}
	return s, nil
}

func ToApplicationNameOrAddressFromString(s string) (string, error) {
	if s == "" {
		return "", fmt.Errorf("application name or address cannot be empty")
	}
	if len(s) >= 3 && (strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X")) {
		_, err := ToAddressFromString(s)
		if err != nil {
			return "", fmt.Errorf("invalid Ethereum address '%s'", s)
		}
		return s, nil
	}
	return ToApplicationNameFromString(s)
}

func ToDefaultBlockFromString(s string) (DefaultBlock, error) {
	var m = map[string]DefaultBlock{
		"latest":    model.DefaultBlock_Latest,
		"pending":   model.DefaultBlock_Pending,
		"safe":      model.DefaultBlock_Safe,
		"finalized": model.DefaultBlock_Finalized,
	}
	if v, ok := m[s]; ok {
		return v, nil
	} else {
		var zeroValue DefaultBlock
		return zeroValue, fmt.Errorf("invalid default block '%s'", s)
	}
}

func ToAuthKindFromString(s string) (AuthKind, error) {
	var m = map[string]AuthKind{
		"private_key":      AuthKindPrivateKeyVar,
		"private_key_file": AuthKindPrivateKeyFile,
		"mnemonic":         AuthKindMnemonicVar, //nolint:goconst // Stable config keyword also appears in generated defaults.
		"mnemonic_file":    AuthKindMnemonicFile,
		"aws":              AuthKindAWS,
	}
	if v, ok := m[s]; ok {
		return v, nil
	} else {
		var zeroValue AuthKind
		return zeroValue, fmt.Errorf("invalid auth kind '%s'", s)
	}
}

func ToRedactedStringFromString(s string) (RedactedString, error) {
	return RedactedString{s}, nil
}

func ToRedactedUint32FromString(s string) (RedactedUint, error) {
	value, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		cause := strconv.ErrSyntax
		if errors.Is(err, strconv.ErrRange) {
			cause = strconv.ErrRange
		}
		return RedactedUint{}, fmt.Errorf("invalid redacted number: %w", cause)
	}
	return RedactedUint{uint32(value)}, nil
}

// readConfigFile retains filesystem classification without keeping a filename
// in the returned error: operators may accidentally supply a secret as the path.
func readConfigFile(filename string) ([]byte, error) {
	contents, err := os.ReadFile(filename)
	if err == nil {
		return contents, nil
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return nil, pathErr.Err
	}
	return nil, errors.New("cannot read configuration file")
}

// ToHTTPURLFromString applies the HTTP-specific policy without changing DSNs.
func ToHTTPURLFromString(s string) (SafeURL, error) {
	u, err := httpclient.Validate(s)
	if err != nil {
		return SafeURL{}, err
	}
	return NewSafeURL(u), nil
}

func ToURLFromString(s string) (SafeURL, error) {
	result, err := url.Parse(s)
	if err != nil {
		return SafeURL{}, fmt.Errorf("invalid URL [Redacted]")
	}
	if result.Scheme == "postgres" || result.Scheme == "postgresql" {
		if err := checkDatabaseURL(s, result); err != nil {
			return SafeURL{}, err
		}
	}
	return NewSafeURL(result), nil
}

// checkDatabaseURL rejects the database URLs that the node's database libraries
// read differently. From v5.11, pgx reads a URL like libpq: the last of repeated
// parameters wins, and '#' is part of the text. net/url, and the lib/pq driver of
// the migrations, take the first parameter and cut the URL at '#'.
func checkDatabaseURL(raw string, u *url.URL) error {
	if strings.Contains(raw, "#") {
		return errors.New("invalid database URL [Redacted]: encode '#' as %23")
	}
	for _, values := range u.Query() {
		if len(values) > 1 {
			return errors.New("invalid database URL [Redacted]: repeated parameter")
		}
	}
	return nil
}

// Service name constants for per-service configuration lookup.
const (
	ServiceNode      = "node"
	ServiceAdvancer  = "advancer"
	ServiceClaimer   = "claimer"
	ServiceEvmReader = "evm-reader"
	ServiceJsonrpc   = "jsonrpc-api"
	ServicePrt       = "prt"
	ServiceValidator = "validator"
)

// serviceLogLevelGetters maps service names to their per-service log level getter functions.
var serviceLogLevelGetters = map[string]func() (LogLevel, error){
	ServiceAdvancer:  GetLogLevelAdvancer,
	ServiceClaimer:   GetLogLevelClaimer,
	ServiceEvmReader: GetLogLevelEvmReader,
	ServiceJsonrpc:   GetLogLevelJsonrpcApi,
	ServicePrt:       GetLogLevelPrt,
	ServiceValidator: GetLogLevelValidator,
}

// ResolveServiceLogLevel returns the per-service log level override if set,
// otherwise falls back to the global log level. Invalid override values
// produce a warning log and fall back to the global level.
func ResolveServiceLogLevel(name string, globalLevel LogLevel) LogLevel {
	getter, ok := serviceLogLevelGetters[name]
	if !ok {
		return globalLevel
	}
	level, err := getter()
	if err != nil {
		if !errors.Is(err, ErrNotDefined) {
			slog.Warn("invalid per-service log level override, using global",
				"service", name, "error", err)
		}
		return globalLevel
	}
	return level
}

// Aliases to be used by the generated functions.
var (
	toBool            = strconv.ParseBool
	toUint64          = ToUint64FromString
	toString          = ToStringFromString
	toDuration        = ToDurationFromSeconds
	toLogLevel        = ToLogLevelFromString
	toAuthKind        = ToAuthKindFromString
	toDefaultBlock    = ToDefaultBlockFromString
	toRedactedString  = ToRedactedStringFromString
	toRedactedUint    = ToRedactedUint32FromString
	toURL             = ToURLFromString
	toHTTPURL         = ToHTTPURLFromString
	toMachineLogLevel = ToMachineLogLevelFromString
	toAddress         = ToAddressFromString
)

var (
	notDefinedbool            = func() bool { return false }
	notDefineduint64          = func() uint64 { return 0 }
	notDefinedstring          = func() string { return "" }
	notDefinedDuration        = func() time.Duration { return 0 }
	notDefinedLogLevel        = func() slog.Level { return slog.LevelInfo }
	notDefinedAuthKind        = func() AuthKind { return AuthKindMnemonicVar }
	notDefinedDefaultBlock    = func() model.DefaultBlock { return model.DefaultBlock_Finalized }
	notDefinedRedactedString  = func() RedactedString { return RedactedString{""} }
	notDefinedRedactedUint    = func() RedactedUint { return RedactedUint{0} }
	notDefinedURL             = func() URL { return SafeURL{} }
	notDefinedMachineLogLevel = func() MachineLogLevel { return MachineLogLevelInfo }
	notDefinedAddress         = func() Address { return common.Address{} }
)
