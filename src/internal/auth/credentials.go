package auth

import (
	"net/http"
	"strings"
)

// Classification of the credentials a request to the MCP listener carries.
//
// A client may present its Skein API key in the native header
// X-Skein-Api-Key or the standard way, `Authorization: Bearer ska_…`. The
// rules below decide, for any combination of the two headers, which single
// key the request authenticates with, or that it is refused before any key is
// checked. They are defined once here and used by every consumer: the /mcp
// key check, the OAuth discovery documents (for the log only) and the
// task-monitor door (repeated native header).
//
// The three predicates:
//
//   - IsSkeinKeyValue — a value is a Skein key by the shape skein-api
//     recognises its own keys by (IsAPIKeyShape), and only when every byte is
//     ASCII. A value with a non-ASCII character is never a Skein key, at any
//     length.
//   - nativeKeyValues — the non-empty values of X-Skein-Api-Key, across all
//     header fields and across a comma-separated list inside one field,
//     each trimmed of outer spaces and tabs.
//   - ClassifyMCPCredentials — one of seven outcomes (CredentialOutcome).

// CredentialOutcome is the outcome of ClassifyMCPCredentials. Its value is
// written to the log as is, so it never contains a credential and its field
// name in the log must stay clear of the sanitizer's secret words.
type CredentialOutcome string

const (
	// CredentialsNone — neither a non-empty native header nor a Bearer that
	// is a Skein key. The request goes on without a key (401 on /mcp).
	CredentialsNone CredentialOutcome = "none"
	// CredentialsNative — only X-Skein-Api-Key, one non-empty value.
	CredentialsNative CredentialOutcome = "native_header"
	// CredentialsBearer — `Authorization: Bearer <Skein key>` without a
	// non-empty native header; the Bearer value becomes the key.
	CredentialsBearer CredentialOutcome = "bearer"
	// CredentialsBothMatching — both headers carry the same value; it is
	// one key.
	CredentialsBothMatching CredentialOutcome = "both_matching"
	// CredentialsConflict — both headers carry different values. Refused
	// with 400; no key is checked.
	CredentialsConflict CredentialOutcome = "conflict"
	// CredentialsAuthorizationRepeated — Authorization was sent more than
	// once and one of its values is a Bearer with a Skein key. Refused with
	// 400.
	CredentialsAuthorizationRepeated CredentialOutcome = "authorization_repeated"
	// CredentialsNativeRepeated — X-Skein-Api-Key carries more than one
	// non-empty value, equal or not, in separate fields or comma-separated.
	// Refused with 400; no value is chosen or checked.
	CredentialsNativeRepeated CredentialOutcome = "native_header_repeated"
)

// Reasons of the 400 refusals. They are part of the response contract (the
// `message` of the body and the `error_description` of the challenge) and are
// free of quotes and backslashes, so they are safe inside an RFC 6750
// quoted-string.
const (
	ReasonCredentialsConflict     = "X-Skein-Api-Key and Authorization carry different credentials"
	ReasonAuthorizationRepeated   = "Authorization was sent more than once"
	ReasonNativeKeyHeaderRepeated = "X-Skein-Api-Key was sent more than once"
)

const (
	headerAuthorization = "Authorization"
	bearerScheme        = "Bearer"
	// credentialWhitespace is what a header value is trimmed of: SP and HTAB,
	// the optional whitespace of RFC 9110 §5.6.3, nothing else.
	credentialWhitespace = " \t"
)

// MCPCredentials is the verdict of ClassifyMCPCredentials.
type MCPCredentials struct {
	// Outcome is the rule that decided the request.
	Outcome CredentialOutcome
	// ForeignBearerDropped is true when Authorization was present but
	// carried no Bearer with a Skein key (another scheme, a foreign token, a
	// repeated foreign one). Such a header is dropped and never becomes a
	// credential; the request is classified as if it were absent.
	ForeignBearerDropped bool
	// Key is the chosen key for CredentialsNative, CredentialsBearer and
	// CredentialsBothMatching, and empty for every other outcome.
	Key string
}

// RejectionReason returns the reason of the 400 for the refused outcomes
// (conflict, repeated Authorization, repeated native header), and "" for the
// outcomes that let the request go on.
func (c MCPCredentials) RejectionReason() string {
	switch c.Outcome {
	case CredentialsConflict:
		return ReasonCredentialsConflict
	case CredentialsAuthorizationRepeated:
		return ReasonAuthorizationRepeated
	case CredentialsNativeRepeated:
		return ReasonNativeKeyHeaderRepeated
	default:
		return ""
	}
}

// IsSkeinKeyValue reports whether v is a Skein key value: it has the shape of
// a Skein API key (IsAPIKeyShape) and every byte of it is ASCII (0x00–0x7F).
// Issued keys are always ASCII; a value with any non-ASCII byte is foreign at
// any length. Like IsAPIKeyShape it is a classification, not a check of the
// key.
func IsSkeinKeyValue(v string) bool {
	if !IsAPIKeyShape(v) {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] > 0x7F {
			return false
		}
	}
	return true
}

// nativeKeyValues returns the non-empty values of X-Skein-Api-Key: every
// header field, each split at commas, each part trimmed of outer spaces and
// tabs. A part that is empty after trimming is not a value.
func nativeKeyValues(h http.Header) []string {
	var values []string
	for _, field := range h.Values(HeaderAPIKey) {
		for _, part := range strings.Split(field, ",") {
			if v := strings.Trim(part, credentialWhitespace); v != "" {
				values = append(values, v)
			}
		}
	}
	return values
}

// bearerToken parses one Authorization field value as Bearer credentials
// (RFC 9110 §11.6.2, RFC 6750 §2.1): the value trimmed of outer spaces and
// tabs, the scheme "Bearer" in any letter case, at least one space, then the
// token with leading spaces removed. Any other scheme, a scheme that merely
// starts with "Bearer", or an empty token is not a Bearer.
func bearerToken(field string) (string, bool) {
	v := strings.Trim(field, credentialWhitespace)
	if len(v) <= len(bearerScheme) {
		return "", false
	}
	if !strings.EqualFold(v[:len(bearerScheme)], bearerScheme) {
		return "", false
	}
	if v[len(bearerScheme)] != ' ' {
		return "", false
	}
	token := strings.TrimLeft(v[len(bearerScheme):], " ")
	return token, token != ""
}

// ClassifyMCPCredentials classifies the credentials of a request by the
// headers h. The rules apply in this order; the first that matches decides:
//
//  1. CredentialsAuthorizationRepeated — Authorization has more than one
//     field and at least one of them is a Bearer whose token is a Skein key
//     (IsSkeinKeyValue).
//  2. CredentialsNativeRepeated — nativeKeyValues has two or more values,
//     with or without a Bearer.
//  3. With at most one native value: none, native, bearer, both matching or
//     conflict, comparing the native value and the Bearer byte for byte.
//
// An Authorization that is not a Bearer with a Skein key is dropped and sets
// ForeignBearerDropped; the classification then goes on as if it were
// absent. The function only reads h.
func ClassifyMCPCredentials(h http.Header) MCPCredentials {
	authFields := h.Values(headerAuthorization)
	var bearers []string
	for _, field := range authFields {
		if token, ok := bearerToken(field); ok && IsSkeinKeyValue(token) {
			bearers = append(bearers, token)
		}
	}
	foreignDropped := len(authFields) > 0 && len(bearers) == 0

	if len(authFields) > 1 && len(bearers) > 0 {
		return MCPCredentials{Outcome: CredentialsAuthorizationRepeated}
	}

	native := nativeKeyValues(h)
	if len(native) > 1 {
		return MCPCredentials{Outcome: CredentialsNativeRepeated, ForeignBearerDropped: foreignDropped}
	}

	hasNative := len(native) == 1
	hasBearer := len(bearers) == 1
	switch {
	case hasNative && hasBearer:
		if native[0] != bearers[0] {
			return MCPCredentials{Outcome: CredentialsConflict}
		}
		return MCPCredentials{Outcome: CredentialsBothMatching, Key: native[0]}
	case hasBearer:
		return MCPCredentials{Outcome: CredentialsBearer, Key: bearers[0]}
	case hasNative:
		return MCPCredentials{Outcome: CredentialsNative, ForeignBearerDropped: foreignDropped, Key: native[0]}
	default:
		return MCPCredentials{Outcome: CredentialsNone, ForeignBearerDropped: foreignDropped}
	}
}
