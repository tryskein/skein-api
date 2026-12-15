#!/usr/bin/env bash
#
# generate-public-openapi.sh — regenerate the public OpenAPI 3.1 document.
#
# The public API (package internal/publicapi) is documented with swag v2
# annotations; the internal API keeps swag v1 (see AGENTS.md, "API docs").
# swag v2 names its output <instance>_swagger.json and has no option for the
# file name, so the document is generated into a temporary directory and
# moved to its committed path, src/internal/publicapi/openapi/openapi.json.
# CI runs this same script and fails when the committed file differs.
#
# The operations answer with the domain types of other packages of this module
# (projects.ProjectDTO, …), so swag parses the models of the dependencies
# (--parseDependencyLevel 1, models only) including internal packages.
#
# Needs go (the swag tool comes from go.mod) and python3 (stdlib only).
#
# Usage: scripts/generate-public-openapi.sh   (from any directory)
set -euo pipefail

src_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../src" && pwd)"
out_dir="$src_dir/internal/publicapi/openapi"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

cd "$src_dir"
go tool github.com/swaggo/swag/v2/cmd/swag init --v3.1 --quiet \
  -g doc.go -d internal/publicapi \
  --parseInternal --parseDependencyLevel 1 \
  --instanceName public --outputTypes json -o "$tmp_dir"

# swag v2 cannot tell which members a response always carries; requiredgen
# declares as required every member its Go struct writes without omitempty
# (see its doc comment). The step below rewrites the file in its final form.
go run ./internal/publicapi/openapi/requiredgen "$tmp_dir/public_swagger.json"

# swag v2 always writes "externalDocs": {"description": "", "url": ""} when no
# @externalDocs is declared. OpenAPI 3.1 requires externalDocs.url to be a
# URI, so that empty object makes the document invalid; it is dropped here.
# A declared (non-empty) externalDocs is kept as generated.
#
# swag v2 cannot say that a field may be null in OpenAPI 3.1 (a type array
# with "null"). A field the server answers as null (a Go pointer without
# omitempty) is tagged extensions:"x-nullable" instead; here each such
# property becomes its 3.1 form: "type": [<type>, "null"], or, for a
# reference, "anyOf": [<the reference>, {"type": "null"}]; an enum of the
# property gets null as well. x-nullable with a value other than true, or on
# any other shape, stops the script: the tag would otherwise be silently lost.
#
# swag v2 has no tag for minProperties nor for an object that refuses
# members it does not describe. A map property tagged
# extensions:"x-min-properties=<n>" gets "minProperties": <n>; a member tagged
# extensions:"x-closed-body" makes its component schema
# "additionalProperties": false (the decoder of the body refuses unknown
# members). Any other shape, value or place of these tags stops the script.
#
# A schema served on its own is carried whole as a component, not restated in
# Go: SCHEMA_FILES names each (the manifest of the import, the same bytes the
# agent listener serves). Its $schema and $id are dropped and its internal
# references ("#/$defs/…") point into the component.
#
# A part of a multipart body is bound to such a schema by the operation
# extension x-skein-part-schemas, {"<part>": "<component>"} (swag keeps an
# operation extension on the responses object): the part becomes a JSON part,
# its schema a reference to the component (the parsed value of the part, a
# JSON object), its description kept beside the reference, and the encoding
# of the body says application/json. An unknown part or component stops the
# script.
#
# Two @Failure lines of one status make a oneOf (swag v2). Its alternatives
# must exclude each other, or a body would match both: each alternative that
# does not declare a member another alternative requires becomes
# {"allOf": [<it>], "not": {"anyOf": [{"required": [<member>]}, …]}}.
# Alternatives that still cannot be told apart by their members stop the
# script.
python3 -I - "$tmp_dir/public_swagger.json" \
  "ImportManifestV1=$src_dir/internal/imports/assets/schema/skein-import/v1/manifest.schema.json" <<'PY'
import json
import sys

path = sys.argv[1]
with open(path, encoding="utf-8") as f:
    doc = json.load(f)
if doc.get("externalDocs") == {"description": "", "url": ""}:
    del doc["externalDocs"]


def nullable(prop, where):
    if "enum" in prop and None not in prop["enum"]:
        prop["enum"].append(None)
    if isinstance(prop.get("type"), str):
        prop["type"] = [prop["type"], "null"]
        return prop
    if "$ref" in prop or "allOf" in prop:
        target = {k: prop.pop(k) for k in ("$ref", "allOf") if k in prop}
        prop["anyOf"] = [target, {"type": "null"}]
        return prop
    sys.exit(f"x-nullable on {where}: neither a type nor a reference")


def walk(node, where):
    if isinstance(node, dict):
        if "x-nullable" in node:
            mark = node.pop("x-nullable")
            if mark is not True:
                sys.exit(f"x-nullable on {where} is {mark!r}: the tag is extensions:\"x-nullable\", without a value")
            nullable(node, where)
        for k, v in node.items():
            walk(v, f"{where}/{k}")
    elif isinstance(node, list):
        for i, v in enumerate(node):
            walk(v, f"{where}/{i}")


walk(doc, "#")

schemas = doc["components"]["schemas"]

for name, schema in schemas.items():
    closed = False
    for member, prop in (schema.get("properties") or {}).items():
        where = f"#/components/schemas/{name}/properties/{member}"
        if "x-min-properties" in prop:
            n = prop.pop("x-min-properties")
            if prop.get("type") != "object" or not isinstance(n, str) or not n.isdigit() or int(n) < 1:
                sys.exit(f"x-min-properties on {where} is {n!r}: the tag is x-min-properties=<n>, n >= 1, on a map")
            prop["minProperties"] = int(n)
        if "x-closed-body" in prop:
            if prop.pop("x-closed-body") is not True:
                sys.exit(f"x-closed-body on {where} has a value: the tag is extensions:\"x-closed-body\"")
            closed = True
    if closed:
        if "additionalProperties" in schema:
            sys.exit(f"x-closed-body on #/components/schemas/{name}: the schema already declares additionalProperties")
        schema["additionalProperties"] = False


def leftover(node, where):
    if isinstance(node, dict):
        for k in ("x-min-properties", "x-closed-body"):
            if k in node:
                sys.exit(f"{k} on {where}: only a member of a component schema takes it")
        for k, v in node.items():
            leftover(v, f"{where}/{k}")
    elif isinstance(node, list):
        for i, v in enumerate(node):
            leftover(v, f"{where}/{i}")


leftover(doc, "#")


def rebase(node, base):
    if isinstance(node, dict):
        ref = node.get("$ref")
        if isinstance(ref, str):
            if not ref.startswith("#/"):
                sys.exit(f"{base}: reference {ref!r} leaves the schema")
            node["$ref"] = base + ref[1:]
        for v in node.values():
            rebase(v, base)
    elif isinstance(node, list):
        for v in node:
            rebase(v, base)


for arg in sys.argv[2:]:
    name, _, file = arg.partition("=")
    if name in schemas:
        sys.exit(f"component {name} is generated from Go as well as read from {file}")
    with open(file, encoding="utf-8") as f:
        embedded = json.load(f)
    embedded.pop("$schema", None)
    embedded.pop("$id", None)
    rebase(embedded, "#/components/schemas/" + name)
    schemas[name] = embedded

for route, ops in doc["paths"].items():
    for method, op in ops.items():
        parts = op.get("responses", {}).pop("x-skein-part-schemas", None)
        if parts is None:
            continue
        where = f"{method.upper()} {route}"
        body = op.get("requestBody", {}).get("content", {}).get("multipart/form-data")
        if body is None:
            sys.exit(f"{where}: x-skein-part-schemas without a multipart body")
        props = body["schema"].get("properties", {})
        for part, name in parts.items():
            if part not in props:
                sys.exit(f"{where}: x-skein-part-schemas names the part {part!r} the body does not have")
            if name not in schemas:
                sys.exit(f"{where}: x-skein-part-schemas names the component {name!r} the document does not have")
            ref = {"$ref": "#/components/schemas/" + name}
            if "description" in props[part]:
                ref["description"] = props[part]["description"]
            props[part] = ref
            body.setdefault("encoding", {})[part] = {"contentType": "application/json"}


def resolved(alt, where):
    ref = alt.get("$ref", "")
    prefix = "#/components/schemas/"
    if not ref.startswith(prefix) or ref[len(prefix):] not in schemas:
        sys.exit(f"{where}: an alternative of oneOf is not a component reference")
    return schemas[ref[len(prefix):]]


for route, ops in doc["paths"].items():
    for method, op in ops.items():
        for status, response in op.get("responses", {}).items():
            for media, content in response.get("content", {}).items():
                schema = content.get("schema", {})
                alts = schema.get("oneOf")
                if not alts:
                    continue
                where = f"{method.upper()} {route} {status} {media}"
                shapes = [resolved(a, where) for a in alts]
                declared = [set(s.get("properties", {})) for s in shapes]
                required = [set(s.get("required", [])) for s in shapes]
                for i, alt in enumerate(alts):
                    foreign = sorted(set().union(*(required[j] for j in range(len(alts)) if j != i)) - declared[i])
                    if foreign:
                        # allOf, not a sibling of $ref: tools of OpenAPI 3.0
                        # ignore the siblings of a reference.
                        alts[i] = {"allOf": [alt], "not": {"anyOf": [{"required": [m]} for m in foreign]}}
                for i in range(len(alts)):
                    for j in range(i + 1, len(alts)):
                        if not (required[j] - declared[i]) and not (required[i] - declared[j]):
                            sys.exit(f"{where}: alternatives {i} and {j} of oneOf cannot be told apart by their members")
# Every response of every operation carries X-Request-Id (the request id of
# internal/publicapi/requestid.go); swag v2 has no annotation for a header of
# every response, so the header is one component referenced from each.
doc["components"].setdefault("headers", {})["X-Request-Id"] = {
    "description": "The id of the request: the one the client sent in X-Request-Id when it was acceptable "
    "(1-128 characters of A-Z a-z 0-9 . _ : -, not in the form of an API key), otherwise a new one. "
    "A problem document carries the same value in requestId.",
    "schema": {"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[A-Za-z0-9._:-]+$"},
}
for route, ops in doc["paths"].items():
    for method, op in ops.items():
        for status, response in op.get("responses", {}).items():
            if not isinstance(response, dict) or status.startswith("x-"):
                continue
            response.setdefault("headers", {})["X-Request-Id"] = {"$ref": "#/components/headers/X-Request-Id"}
# swag v2 cannot declare maxItems of a parameter, and writes a
# collectionFormat(csv) array as style form without explode, which in
# OpenAPI 3.1 means one parameter per value. A comma-separated list is
# tagged extensions(x-max-items=N,x-explode=false) on its schema instead;
# here x-max-items becomes the schema's maxItems and x-explode the
# parameter's explode. A value of another form stops the script.
for route, ops in doc["paths"].items():
    for method, op in ops.items():
        if not isinstance(op, dict):
            continue
        for param in op.get("parameters", []):
            schema = param.get("schema", {})
            where = f"{method.upper()} {route} parameter {param.get('name')}"
            if "x-max-items" in schema:
                mark = str(schema.pop("x-max-items"))
                if not mark.isdigit() or schema.get("type") != "array":
                    sys.exit(f"x-max-items on {where} is {mark!r}: a whole number on an array")
                schema["maxItems"] = int(mark)
            if "x-explode" in schema:
                mark = str(schema.pop("x-explode")).lower()
                if mark not in ("true", "false"):
                    sys.exit(f"x-explode on {where} is {mark!r}: true or false")
                param["explode"] = mark == "true"
# Every operation, getOpenApi included, accepts an X-Request-Id the client
# proposes (internal/publicapi/requestid.go#acceptRequestID); an unacceptable
# value is replaced, never refused.
doc["components"].setdefault("parameters", {})["X-Request-Id"] = {
    "name": "X-Request-Id",
    "in": "header",
    "required": False,
    "description": "An id the client proposes for the request. It is taken over when the header is sent once with "
    "1-128 characters of A-Z a-z 0-9 . _ : - and does not start with ska_ in any case (the form of an API key); "
    "any other value, or the header sent more than once, is not refused and not echoed: the request gets a new "
    "id. The response carries the id in X-Request-Id, and a problem document in requestId.",
    "schema": {"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[A-Za-z0-9._:-]+$"},
}
for route, ops in doc["paths"].items():
    for method, op in ops.items():
        if not isinstance(op, dict) or "responses" not in op:
            continue
        op.setdefault("parameters", []).append({"$ref": "#/components/parameters/X-Request-Id"})
# An answer to a request the request limit of the key counted carries the
# snapshot of that count (internal/publicapi/auth.go#setRateLimitHeaders):
# declared on every response of an operation with a key except 401, whose
# key was not counted. A 429 carries them only when the request limit
# refused it; the 429 of failed authentications comes before the count and
# has none. An operation without a key (getOpenApi) has none.
counted = " Sent only when the request limit of the key counted the request: not on a 429 of failed " \
    "authentications (limit auth_failures), which comes before the count."
rate_limit_headers = {
    "RateLimit-Limit": "The number of requests the key may make in one window of a minute on this replica." + counted,
    "RateLimit-Remaining": "How many more requests the key may make in the window on this replica, taken when this "
    "request was counted; 0 on a 429 of the request limit. A window may start anew early (an eviction from the "
    "table of windows, a restart of the replica): then it counts from the limit again." + counted,
    "RateLimit-Reset": "Whole seconds, rounded up, until the window ends, taken when this request was counted "
    "(1-60); on a 429 of the request limit the same as Retry-After." + counted,
}
rate_limit_schemas = {
    "RateLimit-Limit": {"type": "integer", "minimum": 1},
    "RateLimit-Remaining": {"type": "integer", "minimum": 0},
    "RateLimit-Reset": {"type": "integer", "minimum": 1, "maximum": 60},
}
for name, description in rate_limit_headers.items():
    doc["components"]["headers"][name] = {"description": description, "schema": rate_limit_schemas[name]}
for route, ops in doc["paths"].items():
    for method, op in ops.items():
        if not any(requirement for requirement in op.get("security", [])):
            continue
        for status, response in op.get("responses", {}).items():
            if not isinstance(response, dict) or status.startswith("x-") or status == "401":
                continue
            for name in rate_limit_headers:
                response["headers"][name] = {"$ref": "#/components/headers/" + name}
with open(path, "w", encoding="utf-8") as f:
    json.dump(doc, f, indent=4, ensure_ascii=False)
PY

mkdir -p "$out_dir"
mv "$tmp_dir/public_swagger.json" "$out_dir/openapi.json"
