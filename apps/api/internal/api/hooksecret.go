package api

import (
	"errors"
	"log"
	"net/http"
)

// A hook's signing secret may be supplied by the sender (POST
// .../expose/hook {"signingSecret": "..."}): a sender such as liveconv makes
// its own HMAC key for its webhook subscription and cannot take ours. It is
// sealed with the same box as a generated one and is never echoed back, in
// the answer, an error or the log; rotate replaces the active one. Only a
// hook signs, so an MCP token refuses the field.

const (
	minSuppliedSecret = 32
	maxSuppliedSecret = 256
)

var (
	errSuppliedSecretShape = errors.New("signingSecret must be 32 to 256 printable ASCII characters with no whitespace")
	errSuppliedSecretKind  = errors.New("signingSecret is for a hook; an MCP token is not signed")
	errSuppliedSecretNoKey = errors.New("signed hooks are off: the server has no secret key (WFX_SECRET_KEY), so a signingSecret cannot be stored")
)

// validSuppliedSecret: 32 to 256 bytes, each printable ASCII, none a space.
// The refusal never contains the value.
func validSuppliedSecret(v string) error {
	if len(v) < minSuppliedSecret || len(v) > maxSuppliedSecret {
		return errSuppliedSecretShape
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c <= ' ' || c > '~' {
			return errSuppliedSecretShape
		}
	}
	return nil
}

// auditSuppliedSecret records who set a supplied signing secret, where. Never
// the value.
func auditSuppliedSecret(r *http.Request, project, workflow string, rotate bool) {
	log.Printf("auth: AUDIT hook secret set from supplied value: actor %q project %q workflow %q rotate %v",
		actorOf(r, stepBody{}).ID, project, workflow, rotate)
}
