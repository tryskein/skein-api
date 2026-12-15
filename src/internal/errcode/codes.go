package errcode

// The closed set. Each code names its class and its transience; the
// comment next to a code is what an agent or an API client reads it as.
//
// Transient codes are exactly those whose outcome depends on state that
// changes without the client: a lost serialization race, a concurrent write
// not yet visible, a claim held by another holder, an unavailable dependency,
// a batch row cut by a deadline before it ran.
var (
	// Objects that do not exist or are outside the caller's reach.
	ProjectNotFound    = define("project_not_found", ClassNotFound, Permanent)
	IssueNotFound      = define("issue_not_found", ClassNotFound, Permanent)
	ParentNotFound     = define("parent_not_found", ClassNotFound, Permanent)
	UserNotFound       = define("user_not_found", ClassNotFound, Permanent)
	MemberNotFound     = define("member_not_found", ClassNotFound, Permanent)
	SpaceNotFound      = define("space_not_found", ClassNotFound, Permanent)
	AttachmentNotFound = define("attachment_not_found", ClassNotFound, Permanent)
	RepoNotFound       = define("repo_not_found", ClassNotFound, Permanent)
	DependencyNotFound = define("dependency_not_found", ClassNotFound, Permanent)
	ReminderNotFound   = define("reminder_not_found", ClassNotFound, Permanent)
	CommentNotFound    = define("comment_not_found", ClassNotFound, Permanent)
	MonitorNotFound    = define("monitor_not_found", ClassNotFound, Permanent)
	// ComponentNotFound — the {component} of a public API path is not a
	// component of the project (MCP names a component by argument and
	// answers validation_error).
	ComponentNotFound = define("component_not_found", ClassNotFound, Permanent)
	// NotificationNotFound and WatchFilterNotFound — the {notification} or
	// the {filter} of a public API path is not the caller's within reach
	// (MCP names them by argument and answers validation_error).
	NotificationNotFound = define("notification_not_found", ClassNotFound, Permanent)
	WatchFilterNotFound  = define("watch_filter_not_found", ClassNotFound, Permanent)
	// ThemeNotFound — the theme a public API request names (the {theme}
	// of a path, the UUID of forkTheme's source) is not a theme of the
	// caller (MCP and the web UI answer as before).
	ThemeNotFound = define("theme_not_found", ClassNotFound, Permanent)
	// RouteNotFound — no operation of the public API has this path.
	RouteNotFound = define("route_not_found", ClassNotFound, Permanent)

	// Malformed requests.
	ValidationError       = define("validation_error", ClassFormat, Permanent)
	LockRequiredSessionID = define("lock_required_session_id", ClassFormat, Permanent)

	// Identity.
	Unauthenticated = define("unauthenticated", ClassUnauthenticated, Permanent)
	APIKeyRequired  = define("api_key_required", ClassUnauthenticated, Permanent)

	// Rights of the key and roles of its owner.
	//
	// InsufficientScope — the key does not hold the right the operation
	// requires (read, write, manage, admin); checked before any object is
	// looked up, so it never reveals whether the object exists.
	InsufficientScope           = define("insufficient_scope", ClassPermission, Permanent)
	Forbidden                   = define("forbidden", ClassPermission, Permanent)
	NotAdmin                    = define("not_admin", ClassPermission, Permanent)
	NotSpaceMember              = define("not_space_member", ClassPermission, Permanent)
	ExternalCannotCreateProject = define("external_cannot_create_project", ClassPermission, Permanent)
	ForceUnlockForbidden        = define("force_unlock_forbidden", ClassPermission, Permanent)
	InvitationAgentForbidden    = define("invitation_agent_forbidden", ClassPermission, Permanent)
	ReviewForbidden             = define("review_forbidden", ClassPermission, Permanent)

	// Transport refusals of the public API: the request does not reach any
	// operation.
	//
	// MethodNotAllowed — the path exists, the method does not (the Allow
	// header lists the methods it has).
	MethodNotAllowed = define("method_not_allowed", ClassMethod, Permanent)
	// PayloadTooLarge — the request body is larger than 1 MiB (a multipart
	// import: larger than the file limit plus its envelope).
	PayloadTooLarge = define("payload_too_large", ClassPayloadTooLarge, Permanent)
	// UnsupportedMediaType — the request body is not application/json (nor
	// multipart/form-data on the import route).
	UnsupportedMediaType = define("unsupported_media_type", ClassMediaType, Permanent)
	// RequestBodyTimeout — the body of an import request did not arrive
	// within the read limit of the route; nothing was accepted. The same
	// request may succeed over a faster connection.
	RequestBodyTimeout = define("request_body_timeout", ClassFormat, Transient)

	// Optimistic concurrency.
	VersionConflict = define("version_conflict", ClassVersion, Permanent)
	// PreconditionRequired — the operation checks the version of its
	// resource and the request carries no If-Match.
	PreconditionRequired = define("precondition_required", ClassPreconditionRequired, Permanent)

	// Idempotency-Key of the public API.
	//
	// IdempotencyInProgress — the first request with this Idempotency-Key is
	// still being executed; the repeat may be sent again later.
	IdempotencyInProgress = define("idempotency_in_progress", ClassConflict, Transient)
	// IdempotencyKeyReused — the Idempotency-Key was used for the same
	// operation on the same target with a different request body.
	IdempotencyKeyReused = define("idempotency_key_reused", ClassBusiness, Permanent)
	// IdempotencyNotSupported — the operation does not accept
	// Idempotency-Key (only createIssue, createEpic, createComment and
	// closeIssue do; batches never).
	IdempotencyNotSupported = define("idempotency_not_supported", ClassFormat, Permanent)

	// DuplicateSuspected — createIssue found issues like the one asked for
	// and created nothing: the client repeats with force=true or with
	// duplicateOf (the duplicate gate; in MCP the same outcome is
	// decisionRequired). Determined by the request body, so not transient
	// and kept by Idempotency-Key (US-7).
	DuplicateSuspected = define("duplicate_suspected", ClassBusiness, Permanent)

	// Unavailable dependencies.
	AttachmentsUnavailable = define("attachments_unavailable", ClassUnavailable, Transient)
	PreviewUnavailable     = define("preview_unavailable", ClassUnavailable, Transient)
	// DatabaseUnavailable — the database could not be reached (a closed
	// pool, a refused or broken connection).
	DatabaseUnavailable = define("database_unavailable", ClassUnavailable, Transient)
	// SemanticSearchUnavailable — a continued page of a cross-project
	// issue search whose semantic layer takes part could not read that
	// layer (the embedder or its query failed); without it the page would
	// break the walk the earlier pages started.
	SemanticSearchUnavailable = define("semantic_search_unavailable", ClassUnavailable, Transient)

	// RateLimited — the key made more requests in the current minute than
	// the public API allows, or the client address failed authentication
	// too often; Retry-After says when the window ends.
	RateLimited = define("rate_limited", ClassRateLimited, Transient)

	// Failures inside the service.
	InternalError = define("internal_error", ClassInternal, Permanent)

	// Domain refusals that may resolve without the client.
	AlreadyClaimed                = define("already_claimed", ClassBusiness, Transient)
	LockedByOther                 = define("locked_by_other", ClassBusiness, Transient)
	ConcurrentChange              = define("concurrent_change", ClassBusiness, Transient)
	SerializationRetry            = define("serialization_retry", ClassBusiness, Transient)
	DependencyTargetNotVisibleYet = define("dependency_target_not_visible_yet", ClassBusiness, Transient)
	RequestCancelled              = define("request_cancelled", ClassBusiness, Transient)
	BatchDeadlineExceeded         = define("batch_deadline_exceeded", ClassBusiness, Transient)

	// Domain refusals.
	DependencyCycle               = define("dependency_cycle", ClassBusiness, Permanent)
	DependencyAlreadyExists       = define("dependency_already_exists", ClassBusiness, Permanent)
	ParentClosed                  = define("parent_closed", ClassBusiness, Permanent)
	ParentWrongProject            = define("parent_wrong_project", ClassBusiness, Permanent)
	IDTaken                       = define("id_taken", ClassBusiness, Permanent)
	ComponentsWrongProject        = define("components_wrong_project", ClassBusiness, Permanent)
	PinnedNoForce                 = define("pinned_no_force", ClassBusiness, Permanent)
	AmbiguousProject              = define("ambiguous_project", ClassBusiness, Permanent)
	NotLockHolder                 = define("not_lock_holder", ClassBusiness, Permanent)
	CannotClaimClosed             = define("cannot_claim_closed", ClassBusiness, Permanent)
	CannotAcceptClosed            = define("cannot_accept_closed", ClassBusiness, Permanent)
	EmailTaken                    = define("email_taken", ClassBusiness, Permanent)
	UsernameTaken                 = define("username_taken", ClassBusiness, Permanent)
	LastAdminCannotDemote         = define("last_admin_cannot_demote", ClassBusiness, Permanent)
	MemberViaSpace                = define("member_via_space", ClassBusiness, Permanent)
	PersonalSpace                 = define("personal_space", ClassBusiness, Permanent)
	ExternalUser                  = define("external_user", ClassBusiness, Permanent)
	AlreadyMember                 = define("already_member", ClassBusiness, Permanent)
	NoSeats                       = define("no_seats", ClassBusiness, Permanent)
	SpaceRequired                 = define("space_required", ClassBusiness, Permanent)
	SpaceChangeForbidden          = define("space_change_forbidden", ClassBusiness, Permanent)
	AssigneeNotAllowed            = define("assignee_not_allowed", ClassBusiness, Permanent)
	PrefixTaken                   = define("prefix_taken", ClassBusiness, Permanent)
	PrefixInvalid                 = define("prefix_invalid", ClassBusiness, Permanent)
	ProjectNameTaken              = define("project_name_taken", ClassBusiness, Permanent)
	ProjectQuota                  = define("project_quota", ClassBusiness, Permanent)
	StorageQuota                  = define("storage_quota", ClassBusiness, Permanent)
	AdminRoleDisabled             = define("admin_role_disabled", ClassBusiness, Permanent)
	AttachmentNotReady            = define("attachment_not_ready", ClassBusiness, Permanent)
	AttachmentObjectMissing       = define("attachment_object_missing", ClassBusiness, Permanent)
	AttachmentLimitExceeded       = define("attachment_limit_exceeded", ClassBusiness, Permanent)
	AttachmentMIMEBlocked         = define("attachment_mime_blocked", ClassBusiness, Permanent)
	AttachmentTooLarge            = define("attachment_too_large", ClassBusiness, Permanent)
	RepoAmbiguous                 = define("repo_ambiguous", ClassBusiness, Permanent)
	ParentAlreadySet              = define("parent_already_set", ClassBusiness, Permanent)
	ReparentSelf                  = define("reparent_self", ClassBusiness, Permanent)
	ReparentCrossProject          = define("reparent_cross_project", ClassBusiness, Permanent)
	CloseOutcomeLinkRequired      = define("close_outcome_link_required", ClassBusiness, Permanent)
	ReminderTargetAmbiguous       = define("reminder_target_ambiguous", ClassBusiness, Permanent)
	UnknownThemeRole              = define("unknown_theme_role", ClassBusiness, Permanent)
	CannotPromoteLockedToStanding = define("cannot_promote_locked_to_standing", ClassBusiness, Permanent)
	CannotWorkStandingDirectly    = define("cannot_work_standing_directly", ClassBusiness, Permanent)
	CannotDeferStanding           = define("cannot_defer_standing", ClassBusiness, Permanent)
	NestedStandingForbidden       = define("nested_standing_forbidden", ClassBusiness, Permanent)
	BlockerTargetStanding         = define("blocker_target_standing", ClassBusiness, Permanent)
	CannotClaimStanding           = define("cannot_claim_standing", ClassBusiness, Permanent)
	StandingHasOpenChildren       = define("standing_has_open_children", ClassBusiness, Permanent)
)

// Codes of the issue-tree import (skein_import and /api/v1/imports). The
// client action of each is in the published catalogue of the import
// (internal/imports/assets/errors.json); imports.MustCoverCatalogue keeps
// that catalogue and these codes equal. The public API answers every refusal
// of an import call with 422 (the specification of POST /api/v1/imports), so
// the refusals of the call are business codes; only a lost right (403) and
// the unavailable snapshot store or stopping process (503) keep their class.
var (
	// Input of the call.
	DryRunRequiresFile    = define("dry_run_requires_file", ClassBusiness, Permanent)
	UploadNotFound        = define("upload_not_found", ClassNotFound, Permanent)
	UploadMissing         = define("upload_missing", ClassBusiness, Permanent)
	UploadSnapshotGone    = define("upload_snapshot_gone", ClassBusiness, Permanent)
	UploadSizeMismatch    = define("upload_size_mismatch", ClassBusiness, Permanent)
	UploadProjectMismatch = define("upload_project_mismatch", ClassBusiness, Permanent)
	// UploadLimitExceeded — too many uploads of the caller wait for an
	// import; they leave that state by being used or by age.
	UploadLimitExceeded = define("upload_limit_exceeded", ClassBusiness, Transient)
	ImportTooLarge      = define("import_too_large", ClassBusiness, Permanent)
	// ImportRateLimited — the caller made more import calls with a file
	// in the sliding hour than allowed; refused before the file is read.
	ImportRateLimited = define("import_rate_limited", ClassBusiness, Transient)
	Sha256Mismatch    = define("sha256_mismatch", ClassBusiness, Permanent)
	ProjectMismatch   = define("project_mismatch", ClassBusiness, Permanent)
	ImportNotFound    = define("import_not_found", ClassNotFound, Permanent)
	ResultNotFound    = define("result_not_found", ClassNotFound, Permanent)
	// AttachmentImportPending — the ordinary confirmation of an attachment
	// was asked for a pending attachment an import permission holds.
	AttachmentImportPending = define("attachment_import_pending", ClassBusiness, Permanent)

	// Format of the manifest.
	SchemaUnsupported  = define("schema_unsupported", ClassFormat, Permanent)
	UnknownField       = define("unknown_field", ClassFormat, Permanent)
	DuplicateJSONField = define("duplicate_json_field", ClassFormat, Permanent)
	// InvalidJSON — the manifest is not one valid JSON value; the finding
	// gives the line and the column.
	InvalidJSON = define("invalid_json", ClassFormat, Permanent)

	// Semantics of the manifest.
	//
	// DuplicateKey — two items of the manifest have the same key in NFC.
	DuplicateKey = define("duplicate_key", ClassBusiness, Permanent)
	// UnknownKey — a parent, a close target or an end of an edge names a
	// key no item of the manifest has.
	UnknownKey              = define("unknown_key", ClassBusiness, Permanent)
	ParentCycle             = define("parent_cycle", ClassBusiness, Permanent)
	UnitOrderCycle          = define("unit_order_cycle", ClassBusiness, Permanent)
	GateNotAllowed          = define("gate_not_allowed", ClassBusiness, Permanent)
	DependencySelfReference = define("dependency_self_reference", ClassBusiness, Permanent)
	DuplicateEdge           = define("duplicate_edge", ClassBusiness, Permanent)
	CloseTargetConflict     = define("close_target_conflict", ClassBusiness, Permanent)
	IDNotAllowed            = define("id_not_allowed", ClassBusiness, Permanent)
	IDRequired              = define("id_required", ClassBusiness, Permanent)
	// ImportRejected — the manifest has errors; the response lists them.
	ImportRejected = define("import_rejected", ClassBusiness, Permanent)

	// Conflicts with an import record of the same importId.
	//
	// ImportInProgress — another file with this importId is being
	// imported; if that import fails, the importId becomes free.
	ImportInProgress      = define("import_in_progress", ClassBusiness, Transient)
	ImportIDConflict      = define("import_id_conflict", ClassBusiness, Permanent)
	ImportOptionsConflict = define("import_options_conflict", ClassBusiness, Permanent)

	// Execution.
	//
	// ImportFailed — the execution failed without a named refusal (internal
	// retries exhausted, the executor stopped); a repeat may succeed.
	ImportFailed = define("import_failed", ClassBusiness, Transient)
	// ImportTimeout — an atomic import did not finish within E; the same
	// manifest needs per-node or a split.
	ImportTimeout = define("import_timeout", ClassBusiness, Permanent)
	// ImportPrecheckTimeout — the check before any write did not finish
	// within the response window.
	ImportPrecheckTimeout = define("import_precheck_timeout", ClassBusiness, Transient)
	// ImportGrantRevoked — the key of the original call lost the write
	// authority between phases or passes.
	ImportGrantRevoked = define("import_grant_revoked", ClassPermission, Permanent)
	// StorageQuotaExceeded — the space has no room for the snapshot of the
	// import; a repeat succeeds once room is freed.
	StorageQuotaExceeded = define("storage_quota_exceeded", ClassBusiness, Transient)
	// TargetDeleted — an edge of a per-node import waits for an issue of
	// the same import that people deleted; the edge is refused for good.
	TargetDeleted          = define("target_deleted", ClassBusiness, Permanent)
	LinkChangedAfterImport = define("link_changed_after_import", ClassBusiness, Permanent)
	ResultUnavailable      = define("result_unavailable", ClassUnavailable, Transient)
	// ImportAdmissionClosed — the process stops and admits no new import.
	ImportAdmissionClosed = define("import_admission_closed", ClassUnavailable, Transient)
)
