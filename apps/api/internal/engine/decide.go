package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	tn "github.com/muthuishere/toolnexus/golang"

	"github.com/muthuishere/wfnexus/apps/api/internal/judge"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// decisionRecord is what we store and show: the typed answers plus the two
// caveats that decide whether a number may be thresholded at all.
type decisionRecord struct {
	Model      string                 `json:"model"`
	Calibrated bool                   `json:"calibrated"`
	Answers    map[string]answerValue `json:"answers"`
	CostUSD    *float64               `json:"costUsd,omitempty"`
}

type answerValue struct {
	Type          string             `json:"type"`
	Noul          *float64           `json:"noul,omitempty"`
	Choice        string             `json:"choice,omitempty"`
	Score         *float64           `json:"score,omitempty"`
	Confidence    *float64           `json:"confidence,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Legend        map[string]string  `json:"legend,omitempty"`
	NearUniform   bool               `json:"nearUniform,omitempty"`
}

// toQuestions converts the YAML questions into toolnexus questions — the same
// conversion `wfx judge` uses (package judge), so a question means one thing.
func toQuestions(qs map[string]workflow.Question) (map[string]tn.Question, error) {
	return judge.Questions(qs)
}

// decide runs the step's classifier pass before its agent starts: typed
// questions on a small model, answered in one round trip.
func (e *Engine) decide(ctx context.Context, runID uuid.UUID, step *workflow.Step, data workflow.TemplateData) (*decisionRecord, map[string]any, error) {
	if step.Decide == nil {
		return nil, nil, nil
	}
	state, err := workflow.Render(step.Decide.State, data)
	if err != nil {
		return nil, nil, fmt.Errorf("decide state: %w", err)
	}
	questions, err := toQuestions(step.Decide.Questions)
	if err != nil {
		return nil, nil, err
	}
	c, err := e.classifierFor(ctx, step, e.projectOfRun(ctx, runID))
	if err != nil {
		return nil, nil, err
	}
	d, err := c.Evaluate(ctx, state, questions)
	if err != nil {
		return nil, nil, fmt.Errorf("classifier: %s", scrub(err.Error()))
	}

	rec := &decisionRecord{Model: d.Model, Calibrated: d.Calibrated, Answers: map[string]answerValue{}}
	// Cost is nil when the backend does not report one — absent is NOT zero, and
	// printing $0.00 for "this backend does not say" would be a lie about money.
	rec.CostUSD = d.Usage.Cost
	// vals is the flat view prompts and gates read: {"fixability": 1.8, ...}
	vals := map[string]any{}
	for key, q := range step.Decide.Questions {
		switch q.Type {
		case "noul":
			a, err := d.Noul(key)
			if err != nil {
				return nil, nil, err
			}
			v := a.Noul
			rec.Answers[key] = answerValue{Type: "noul", Noul: &v}
			vals[key] = v
		case "choice":
			a, err := d.Choice(key)
			if err != nil {
				return nil, nil, err
			}
			conf := a.Confidence
			rec.Answers[key] = answerValue{Type: "choice", Choice: a.Choice, Confidence: &conf,
				Probabilities: a.Probabilities, NearUniform: a.NearUniform}
			vals[key] = a.Choice
		case "score":
			a, err := d.Score(key)
			if err != nil {
				return nil, nil, err
			}
			v, conf := a.Score, a.Confidence
			rec.Answers[key] = answerValue{Type: "score", Score: &v, Confidence: &conf,
				Probabilities: a.Probabilities, Legend: a.Legend}
			vals[key] = v
		}
	}
	e.emit(ctx, runID, step.ID, "decision", rec)
	return rec, vals, nil
}

// classifierFor builds the judge a step asked for, for a run of project.
//
// A step's `classifier:` names a registry entry — any JEV model an install has
// configured. It used to be validated at load and then IGNORED: every decide
// ran on the global default, so a step naming another model quietly got a
// different one. Now the entry is what runs, and only a step that names none
// falls back to the process default.
//
// The default: systemone over OpenRouter with typesafe/jev-1.13; the library's
// own default base 400s ("Unknown model"), so base URL and model are always set
// explicitly. Verified in spikes/04-classifier.
//
// THE KEY IS THE RUN'S PROJECT'S (byok.go): it is looked up in the project's
// env (an organization's own, with its own endpoint in
// WFX_CLASSIFIER_BASE_URL), and — for a default-tenant project only — then
// in this process's environment. It is handed to THIS client, per call, on
// its transport. It is never put in the process environment: an os.Setenv
// is process-wide, and one project's key would be read by every other
// project's judge after it.
func (e *Engine) classifierFor(ctx context.Context, step *workflow.Step, project string) (*tn.Classifier, error) {
	if e.classifierOpts != nil {
		return tn.CreateClassifier(*e.classifierOpts)
	}
	opts, keyEnv, err := e.classifierOptions(step)
	if err != nil {
		return nil, err
	}
	keys, err := e.keysFor(ctx, project)
	if err != nil {
		return nil, err
	}
	if v := keys.ownEndpoint("WFX_CLASSIFIER_BASE_URL", keyEnv); v != "" {
		opts.BaseURL = v // the project's own endpoint, with its own key
	}
	if keys.isolated {
		// A header that expands ${VAR} would read this process's
		// environment, which is never an organization's.
		// A copy: the map is the registry entry's own, which other
		// projects' judges read.
		kept := map[string]string{}
		for k, v := range opts.Headers {
			if !strings.Contains(v, "$") {
				kept[k] = v
			}
		}
		opts.Headers = kept
	}
	if keyEnv != "" {
		key := keys.lookup(keyEnv)
		if key == "" && keys.isolated {
			return nil, keys.missingKey("the classifier", keyEnv)
		}
		// The key names a variable the client would read from this process;
		// it is given here instead, so no process value reaches the call.
		opts.APIKeyEnv = keyEnv
		opts.HTTPClient = &http.Client{Transport: keyedTransport{key: key}}
	}
	return tn.CreateClassifier(opts)
}

// classifierOptions is the client options and the key variable's NAME for a
// step's classifier: its registry entry, the operator's default entry, or the
// configured default endpoint.
func (e *Engine) classifierOptions(step *workflow.Step) (tn.ClassifierOptions, string, error) {
	name := ""
	if step != nil {
		name = step.Classifier
	}
	// The operator's default classifier stands in for a step that names none,
	// exactly as if it had; an unknown default is refused, not bypassed.
	if name == "" {
		name = e.cfg.DefaultClassifier
	}
	if name != "" {
		entry, err := e.Catalog().Classifiers.Require(name)
		if err != nil {
			return tn.ClassifierOptions{}, "", err
		}
		return judge.Options(entry)
	}
	return tn.ClassifierOptions{
		Style:     tn.StyleSystemOne,
		BaseURL:   e.cfg.ClassifierBaseURL,
		Model:     e.cfg.ClassifierModel,
		APIKeyEnv: e.cfg.ClassifierAPIKeyEnv,
	}, e.cfg.ClassifierAPIKeyEnv, nil
}

// decideGate reports whether a gate's condition is met by the answers.
func decideGate(g workflow.DecideGate, vals map[string]any) bool {
	v, ok := vals[g.Question]
	if !ok {
		return false
	}
	switch {
	case g.Below != nil:
		n, ok := asFloat(v)
		return ok && n < *g.Below
	case g.AtLeast != nil:
		n, ok := asFloat(v)
		return ok && n >= *g.AtLeast
	case g.Is != "":
		s, ok := v.(string)
		return ok && s == g.Is
	}
	return false
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}
