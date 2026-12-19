package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/muthuishere/wfnexus/apps/api/internal/n8nimport"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// maxN8NImportBody caps an n8n workflow export. Exports are text; one past
// 2 MiB is not a workflow somebody drew.
const maxN8NImportBody = 2 << 20

// convertN8N is the converter, behind a variable so a test can stand in for it.
var convertN8N = n8nimport.Convert

// importN8N converts an n8n workflow export into a WFNexus workflow YAML.
//
//	POST /api/workflows/import/n8n[?name=<workflow-name>]
//	body: the n8n export JSON, as n8n downloads it
//	200:  {"name", "yaml", "definition": {...}, "warnings": [...], "nodes", "steps"}
//
// `definition` is the YAML read the way a workflow file is read (strict: an
// unknown key is an error), as the object PUT /api/workflows/{name} takes in
// its `definition` field, so a client with no YAML parser can save what it
// was given. YAML the loader cannot read is a 400, never an answer without it.
//
// It CONVERTS and nothing else: no file is written, no workflow is loaded.
// The caller validates the YAML (POST /api/workflows/validate) and saves it
// (PUT /api/workflows/{name}), and those are where a project, the org guard
// and the runner policy are checked. Authorization is the validate route's
// (roles.go): the body is a draft that belongs to no project.
func (s *Server) importN8N(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxN8NImportBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, errors.New("the n8n export is larger than 2 MiB"))
			return
		}
		writeErr(w, http.StatusBadRequest, errors.New("the request body could not be read"))
		return
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("the body is empty: send the n8n workflow export JSON"))
		return
	}
	// An n8n export is one JSON object. Said here, in one sentence, rather
	// than left to whatever the converter's decoder reports.
	if !json.Valid(raw) || raw[0] != '{' {
		writeErr(w, http.StatusBadRequest, errors.New("the body is not an n8n workflow export: it must be one JSON object"))
		return
	}
	res, err := convertN8N(raw, n8nimport.Options{Name: strings.TrimSpace(r.URL.Query().Get("name"))})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if res == nil || len(res.YAML) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("the n8n export converted to nothing"))
		return
	}
	def, err := workflow.DecodeYAMLStrict(res.YAML)
	if err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("the converted workflow could not be read: %w", err))
		return
	}
	if def.Name == "" {
		def.Name = res.Name
	}
	warnings := res.Warnings
	if warnings == nil {
		warnings = []string{} // an array in the answer, never null
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":       res.Name,
		"yaml":       string(res.YAML),
		"definition": def,
		"warnings":   warnings,
		"nodes":      res.Nodes,
		"steps":      res.Steps,
	})
}
