package imports

import _ "embed"

// SchemaV1 is the value of the `schema` member of a version 1 manifest.
const SchemaV1 = "skein-import/v1"

// Paths of the agent listener that the surfaces of the import publish: the
// schema, the example and the catalogue of codes (INV-16), and the result
// file a result token reads.
const (
	ManifestSchemaPath = "/agent/v1/schemas/skein-import/v1/manifest.schema.json"
	ExamplePath        = "/agent/v1/schemas/skein-import/v1/example.json"
	CataloguePath      = "/agent/v1/schemas/skein-import/errors.json"
	ResultPath         = "/agent/v1/import-result"
)

// manifestSchemaV1 is the JSON Schema of the version 1 manifest. The file in
// the repository and the bytes served at
// /agent/v1/schemas/skein-import/v1/manifest.schema.json are this one embed.
//
//go:embed assets/schema/skein-import/v1/manifest.schema.json
var manifestSchemaV1 []byte

// exampleV1 is the example manifest served at
// /agent/v1/schemas/skein-import/v1/example.json.
//
//go:embed assets/schema/skein-import/v1/example.json
var exampleV1 []byte

// uploadHelper is the upload helper served at /agent/v1/import-helper: a
// static client script, the same bytes for every caller within a build.
//
//go:embed assets/helper/skein-import-upload.py
var uploadHelper []byte

// UploadHelper returns the bytes of the upload helper. The slice is a copy.
func UploadHelper() []byte {
	return append([]byte(nil), uploadHelper...)
}

// ManifestSchemaV1 returns the bytes of the version 1 manifest schema. The
// slice is a copy.
func ManifestSchemaV1() []byte {
	return append([]byte(nil), manifestSchemaV1...)
}

// ExampleV1 returns the bytes of the version 1 example manifest. The slice is
// a copy.
func ExampleV1() []byte {
	return append([]byte(nil), exampleV1...)
}
