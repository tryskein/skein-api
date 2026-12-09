package mcpentry

// The API document of the MCP listener: swag v1 instance "mcp", generated from
// this file's general block and the operations tagged mcp-transport,
// agent-monitor, agent-import and oauth-metadata (see the API documentation section of the
// repository's README for the command).
//
// @title Skein MCP listener
// @version 1.0
// @description The port programmatic clients of skein-api reach directly (SKEIN_MCP_PORT, 5104 by default): the MCP Streamable HTTP endpoint, the routes of the agent task monitor, the documents of the issue-tree import format, the upload form and the result file of an import, and the OAuth 2.0 protected-resource documents. Any other path is 404. Health probes and metrics are served by the internal port, not here.
//
// @securityDefinitions.apikey NativeKeyAuth
// @in header
// @name X-Skein-Api-Key
// @description A Skein API key (ska_…). Exactly one value; together with an Authorization header that carries a different Skein key it is 400 invalid_request.
//
// @securityDefinitions.apikey BearerKeyAuth
// @in header
// @name Authorization
// @description "Bearer <Skein API key>". A Bearer value that is not a Skein key is ignored and the request is treated as one without it.
//
// @securityDefinitions.apikey MonitorTokenAuth
// @in header
// @name X-Skein-Api-Key
// @description The skm_ monitor token a monitor command was minted with (skein_get_monitor_script), sent by the monitor's loader and runner on the routes of /agent/v1 that need it. An API key is not accepted there. A token that is missing, sent more than once, expired, revoked or stopped is 401.
//
// @securityDefinitions.apikey ImportTokenAuth
// @in header
// @name X-Skein-Import-Token
// @description A descriptor token (sku_…) on /agent/v1/import-upload or a result token (skr_…) on /agent/v1/import-result, as skein_import returned it. It reads one upload form or one result file for minutes; it is never read from the URL or from another header, it is not an API key, and only these two routes receive the header.

// mcpTransportPost documents POST on the MCP endpoint. swag reads operations
// only from the comments of function declarations, and the endpoint's handler
// is the MCP SDK's, which carries none; this declaration and the two below
// exist for the document alone and are never called.
//
// @Summary      MCP Streamable HTTP: send a JSON-RPC message
// @Description  The client-to-server half of the MCP Streamable HTTP transport
// @Description  (https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#streamable-http).
// @Description  The API key is taken from X-Skein-Api-Key or from
// @Description  Authorization: Bearer; it is checked before the MCP SDK sees
// @Description  the request. Every other method on /mcp, standard or not,
// @Description  passes the same key check before the SDK answers it.
// @Description  Answers come from three layers: the listener (503 while it
// @Description  stops), the key check (400, 401, 500) and the SDK transport
// @Description  (everything else).
// @Description  Only the format of Mcp-Session-Id is checked: a well-formed
// @Description  id is served whether or not this replica holds its session,
// @Description  an id already passed to DELETE included (sessions are not
// @Description  bound to a replica and an id is never revoked). A request
// @Description  other than initialize without Mcp-Session-Id is 400, one with
// @Description  a malformed id is 404; both carry a JSON-RPC error object with
// @Description  code -32001 and the SDK's message in error.data.detail.
// @Tags         mcp-transport
// @Accept       json
// @Produce      json,text/event-stream
// @Security     NativeKeyAuth
// @Security     BearerKeyAuth
// @Param        Mcp-Session-Id  header  string  false  "Session id the server returned on initialize; absent on initialize itself"
// @Success      200  "a request: the JSON-RPC response, or an SSE stream of messages ending with it"
// @Success      202  "a notification or a response to a server request: accepted, no body"
// @Failure      400  {object}  map[string]any  "invalid_request before the SDK: conflicting keys in X-Skein-Api-Key and Authorization, a repeated Authorization with a Skein key, or a repeated X-Skein-Api-Key (header WWW-Authenticate: Bearer error=\"invalid_request\"); or from the SDK: a Content-Type other than application/json, a body that is not a JSON-RPC message, an unsupported MCP-Protocol-Version; or a request other than initialize without Mcp-Session-Id: JSON-RPC error -32001"
// @Failure      401  {object}  map[string]any  "unauthenticated: no key, or a key that is unknown, revoked, expired or whose owner is deactivated. Header WWW-Authenticate with the RFC 9728 challenge when OAuth discovery is configured"
// @Failure      404  {object}  map[string]any  "a request other than initialize with a malformed Mcp-Session-Id: JSON-RPC error -32001"
// @Failure      500  {object}  map[string]any  "internal_error: the key could not be looked up"
// @Failure      503  {object}  map[string]any  "service_unavailable: the listener is stopping and admits no new request (header Connection: close); retry against another replica"
// @Router       /mcp [post]
// @Router       /mcp/ [post]
func mcpTransportPost() {}

// mcpTransportStream documents GET on the MCP endpoint; see mcpTransportPost.
//
// @Summary      MCP Streamable HTTP: open the server-to-client stream
// @Description  Opens the standalone SSE stream of server-to-client messages
// @Description  (https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#listening-for-messages-from-the-server).
// @Description  The API key is taken from X-Skein-Api-Key or from
// @Description  Authorization: Bearer; it is checked before the MCP SDK sees
// @Description  the request. Every other method on /mcp, standard or not,
// @Description  passes the same key check before the SDK answers it.
// @Description  Answers come from three layers: the listener (503 while it
// @Description  stops), the key check (400, 401, 500) and the SDK transport
// @Description  (everything else).
// @Description  Only the format of Mcp-Session-Id is checked: a malformed id
// @Description  is 404 with the SDK's plain-text message; a well-formed id
// @Description  opens the stream whether or not a session exists under it.
// @Tags         mcp-transport
// @Produce      text/event-stream
// @Security     NativeKeyAuth
// @Security     BearerKeyAuth
// @Param        Mcp-Session-Id  header  string  false  "Session id the server returned on initialize; without it the SDK opens the stream under a new id"
// @Success      200  "the SSE stream; it lasts until the client closes it or the listener stops"
// @Failure      400  {object}  map[string]any  "invalid_request before the SDK: conflicting keys in X-Skein-Api-Key and Authorization, a repeated Authorization with a Skein key, or a repeated X-Skein-Api-Key (header WWW-Authenticate: Bearer error=\"invalid_request\"); or from the SDK: an unsupported MCP-Protocol-Version, or the stream's session could not be registered"
// @Failure      401  {object}  map[string]any  "unauthenticated: no key, or a key that is unknown, revoked, expired or whose owner is deactivated. Header WWW-Authenticate with the RFC 9728 challenge when OAuth discovery is configured"
// @Failure      404  {string}  string  "a malformed Mcp-Session-Id (text/plain body Invalid session ID)"
// @Failure      500  {object}  map[string]any  "internal_error: the key could not be looked up"
// @Failure      503  {object}  map[string]any  "service_unavailable: the listener is stopping and admits no new request (header Connection: close); retry against another replica"
// @Router       /mcp [get]
// @Router       /mcp/ [get]
func mcpTransportStream() {}

// mcpTransportEnd documents DELETE on the MCP endpoint; see mcpTransportPost.
//
// @Summary      MCP Streamable HTTP: release the session's state
// @Description  Releases the state this replica keeps for the session named
// @Description  by Mcp-Session-Id
// @Description  (https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#session-management).
// @Description  The id is not revoked: sessions are not bound to a replica,
// @Description  so a later request with the same well-formed id is served,
// @Description  under a new session state.
// @Description  The API key is taken from X-Skein-Api-Key or from
// @Description  Authorization: Bearer; it is checked before the MCP SDK sees
// @Description  the request. Every other method on /mcp, standard or not,
// @Description  passes the same key check before the SDK answers it.
// @Description  Answers come from three layers: the listener (503 while it
// @Description  stops), the key check (400, 401, 500) and the SDK transport
// @Description  (everything else).
// @Tags         mcp-transport
// @Produce      json
// @Security     NativeKeyAuth
// @Security     BearerKeyAuth
// @Param        Mcp-Session-Id  header  string  true  "Session id the server returned on initialize"
// @Success      200  "the replica's state of the session is released"
// @Failure      400  {object}  map[string]any  "invalid_request before the SDK: conflicting keys in X-Skein-Api-Key and Authorization, a repeated Authorization with a Skein key, or a repeated X-Skein-Api-Key (header WWW-Authenticate: Bearer error=\"invalid_request\"); or from the SDK: an unsupported MCP-Protocol-Version"
// @Failure      401  {object}  map[string]any  "unauthenticated: no key, or a key that is unknown, revoked, expired or whose owner is deactivated. Header WWW-Authenticate with the RFC 9728 challenge when OAuth discovery is configured"
// @Failure      500  {object}  map[string]any  "internal_error: the key could not be looked up"
// @Failure      503  {object}  map[string]any  "service_unavailable: the listener is stopping and admits no new request (header Connection: close); retry against another replica"
// @Router       /mcp [delete]
// @Router       /mcp/ [delete]
func mcpTransportEnd() {}
