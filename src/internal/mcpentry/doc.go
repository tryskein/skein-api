package mcpentry

// The API document of the MCP listener: swag v1 instance "mcp", generated from
// this file's general block and the operations tagged mcp-transport,
// agent-monitor and oauth-metadata (see the API documentation section of the
// repository's README for the command).
//
// @title Skein MCP listener
// @version 1.0
// @description The port programmatic clients of skein-api reach directly (SKEIN_MCP_PORT, 5104 by default): the MCP Streamable HTTP endpoint, the routes of the agent task monitor and the OAuth 2.0 protected-resource documents. Any other path is 404. Health probes and metrics are served by the internal port, not here.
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

// mcpTransportPost documents POST on the MCP endpoint. swag reads operations
// only from the comments of function declarations, and the endpoint's handler
// is the MCP SDK's, which carries none; this declaration exists for the
// document alone and is never called.
//
// @Summary      MCP Streamable HTTP: send a JSON-RPC message
// @Description  The client-to-server half of the MCP Streamable HTTP transport
// @Description  (https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#streamable-http).
// @Description  The API key is taken from X-Skein-Api-Key or from
// @Description  Authorization: Bearer; it is checked before the MCP SDK sees
// @Description  the request. Every other method on /mcp, standard or not,
// @Description  passes the same key check before the SDK answers it.
// @Description  The answers listed here other than 200 are given before the
// @Description  SDK (400, 401, 500) or for a dead session after admission
// @Description  (404); the body of 200 is the transport's.
// @Tags         mcp-transport
// @Accept       json
// @Produce      json,text/event-stream
// @Security     NativeKeyAuth
// @Security     BearerKeyAuth
// @Param        Mcp-Session-Id  header  string  false  "Session id the server returned on initialize; absent on initialize itself"
// @Success      200  "JSON-RPC response, or an SSE stream of them"
// @Failure      400  {object}  map[string]any  "invalid_request: conflicting keys in X-Skein-Api-Key and Authorization, a repeated Authorization with a Skein key, or a repeated X-Skein-Api-Key. Header WWW-Authenticate: Bearer error=\"invalid_request\""
// @Failure      401  {object}  map[string]any  "unauthenticated: no key, or a key that is unknown, revoked, expired or whose owner is deactivated. Header WWW-Authenticate with the RFC 9728 challenge when OAuth discovery is configured"
// @Failure      404  {object}  map[string]any  "JSON-RPC error -32001: the Mcp-Session-Id does not identify a live session"
// @Failure      500  {object}  map[string]any  "internal_error: the key could not be looked up"
// @Router       /mcp [post]
// @Router       /mcp/ [post]
func mcpTransportPost() {}

// mcpTransportStreamAndEnd documents GET and DELETE on the MCP endpoint; see
// mcpTransportPost for why it exists.
//
// @Summary      MCP Streamable HTTP: open the server stream or end the session
// @Description  GET opens the standalone SSE stream of server-to-client
// @Description  messages of a session; DELETE ends the session
// @Description  (https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#streamable-http).
// @Description  The key check is the same as on POST and precedes the MCP
// @Description  SDK. A session that is not live is not 404 here: the SDK
// @Description  answers it in the transport's own way.
// @Tags         mcp-transport
// @Produce      json,text/event-stream
// @Security     NativeKeyAuth
// @Security     BearerKeyAuth
// @Param        Mcp-Session-Id  header  string  true  "Session id the server returned on initialize"
// @Success      200  "GET: the SSE stream; DELETE: the session is ended"
// @Failure      400  {object}  map[string]any  "invalid_request: conflicting keys in X-Skein-Api-Key and Authorization, a repeated Authorization with a Skein key, or a repeated X-Skein-Api-Key. Header WWW-Authenticate: Bearer error=\"invalid_request\""
// @Failure      401  {object}  map[string]any  "unauthenticated: no key, or a key that is unknown, revoked, expired or whose owner is deactivated. Header WWW-Authenticate with the RFC 9728 challenge when OAuth discovery is configured"
// @Failure      500  {object}  map[string]any  "internal_error: the key could not be looked up"
// @Router       /mcp [get]
// @Router       /mcp/ [get]
// @Router       /mcp [delete]
// @Router       /mcp/ [delete]
func mcpTransportStreamAndEnd() {}
