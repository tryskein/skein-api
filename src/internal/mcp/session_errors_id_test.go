package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSetup_POSTSessionError_EchoesRequestID drives POSTs through the real
// Setup() chain and checks the id of the JSON-RPC error that replaces
// mcp-go's session errors. JSON-RPC 2.0 §5: the response id is the id of the
// request; null only when it cannot be detected. A request (method and id)
// gets its own id back, with the status and error.code unchanged; a
// notification has no id and a client response's id names a server request,
// so both keep null.
func TestSetup_POSTSessionError_EchoesRequestID(t *testing.T) {
	const unknownSession = "session-that-was-never-registered"
	cases := []struct {
		name       string
		session    string
		body       string
		wantStatus int
		wantID     string // the raw JSON of the response id
	}{
		{name: "missing session, numeric id", body: `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`,
			wantStatus: http.StatusBadRequest, wantID: `7`},
		{name: "missing session, string id", body: `{"jsonrpc":"2.0","id":"call-42","method":"tools/list"}`,
			wantStatus: http.StatusBadRequest, wantID: `"call-42"`},
		{name: "unknown session, numeric id", session: unknownSession, body: `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"x"}}`,
			wantStatus: http.StatusNotFound, wantID: `9`},
		{name: "unknown session, string id", session: unknownSession, body: `{"jsonrpc":"2.0","id":"abc","method":"tools/list"}`,
			wantStatus: http.StatusNotFound, wantID: `"abc"`},
		{name: "missing session, notification", body: `{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			wantStatus: http.StatusBadRequest, wantID: `null`},
		{name: "unknown session, client response", session: unknownSession, body: `{"jsonrpc":"2.0","id":5,"result":{"content":[]}}`,
			wantStatus: http.StatusNotFound, wantID: `null`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, _ := Setup(nil, 0, nil)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if tc.session != "" {
				req.Header.Set("Mcp-Session-Id", tc.session)
			}

			handler.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d\nbody: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var body struct {
				ID    json.RawMessage `json:"id"`
				Error struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("response is not valid JSON: %v\nbody: %s", err, rec.Body.String())
			}
			// -32001 is the code clients see on the wire, a contract value:
			// it is compared as a literal, not with the constant that
			// produces it.
			if body.Error.Code != -32001 {
				t.Fatalf("error.code = %d, want -32001", body.Error.Code)
			}
			if got := string(bytes.TrimSpace(body.ID)); got != tc.wantID {
				t.Fatalf("id = %s, want %s", got, tc.wantID)
			}
		})
	}
}
