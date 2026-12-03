package aepapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
)

// ChangeTarget mirrors ChangeRequest spec.target.
type ChangeTarget struct {
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Project     string `json:"project,omitempty"`
	Environment string `json:"environment,omitempty"`
}

// ChangeWindow mirrors spec.window.
type ChangeWindow struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// CreateChange is the body of POST /v1/changes.
type CreateChange struct {
	Organization  string          `json:"organization"`
	Operation     string          `json:"operation"`
	Model         string          `json:"model"`
	Target        ChangeTarget    `json:"target"`
	Desired       json.RawMessage `json:"desired,omitempty"`
	Justification string          `json:"justification"`
	Window        *ChangeWindow   `json:"window,omitempty"`
	ExternalRef   string          `json:"externalRef,omitempty"`
}

// IdempotencyKey derives a stable key from the canonical request body, so a
// retried or re-planned apply after a timeout resolves to the same change.
func (c CreateChange) IdempotencyKey() string {
	cc := c
	if len(cc.Desired) > 0 {
		var v any
		if json.Unmarshal(cc.Desired, &v) == nil {
			cc.Desired, _ = json.Marshal(v)
		}
	}
	raw, _ := json.Marshal(cc)
	sum := sha256.Sum256(raw)
	return "tf-" + hex.EncodeToString(sum[:])[:32]
}

// Condition is a Kubernetes condition.
type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

// Approval is one recorded decision.
type Approval struct {
	User     string `json:"user"`
	Role     string `json:"role"`
	Decision string `json:"decision"`
	Time     string `json:"time"`
	Source   string `json:"source"`
}

// ChangeRequest is the part of the ChangeRequest object the provider reads.
type ChangeRequest struct {
	Metadata struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		UID       string            `json:"uid"`
		Created   string            `json:"creationTimestamp"`
		Annot     map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Organization    string          `json:"organization"`
		Operation       string          `json:"operation"`
		Model           string          `json:"model"`
		Target          ChangeTarget    `json:"target"`
		Desired         json.RawMessage `json:"desired,omitempty"`
		Justification   string          `json:"justification"`
		Window          *ChangeWindow   `json:"window,omitempty"`
		Requester       string          `json:"requester"`
		RequesterGroups []string        `json:"requesterGroups,omitempty"`
		ExternalRef     string          `json:"externalRef,omitempty"`
	} `json:"spec"`
	Status struct {
		Phase      string      `json:"phase"`
		TargetKey  string      `json:"targetKey"`
		Approvals  []Approval  `json:"approvals"`
		Attempts   int64       `json:"attempts"`
		Conditions []Condition `json:"conditions"`
	} `json:"status"`
}

// ChangeView is the Change API envelope.
type ChangeView struct {
	ID      string         `json:"id"`
	Request *ChangeRequest `json:"request"`
}

// Terminal phases never change again.
func Terminal(phase string) bool {
	switch phase {
	case "Rejected", "Applied", "Failed", "Expired", "Superseded":
		return true
	}
	return false
}

// Decided reports whether a human decision has been taken or the change no
// longer waits for one.
func Decided(phase string) bool {
	switch phase {
	case "", "Draft", "Pending":
		return false
	}
	return true
}

// Changes is the Change API.
type Changes struct{ *Client }

// Submit posts a change with the idempotency key.
func (c Changes) Submit(ctx context.Context, key string, req CreateChange) (*ChangeView, error) {
	out := &ChangeView{}
	err := c.Do(ctx, http.MethodPost, "/v1/changes", map[string]string{"Idempotency-Key": key}, req, out)
	return out, err
}

// Get reads a change by organization and object name.
func (c Changes) Get(ctx context.Context, org, name string) (*ChangeView, error) {
	out := &ChangeView{}
	err := c.Do(ctx, http.MethodGet, "/v1/changes/"+PathEscape(org)+"/"+PathEscape(name), nil, nil, out)
	return out, err
}

// Read is the AEP read API.
type Read struct{ *Client }

// Me returns GET /v1/me.
func (r Read) Me(ctx context.Context) (*Me, error) {
	out := &Me{}
	err := r.Do(ctx, http.MethodGet, "/v1/me", nil, nil, out)
	return out, err
}

// Me is the caller's identity projection.
type Me struct {
	Username      string          `json:"username"`
	Organizations []OrgMembership `json:"organizations"`
}

// OrgMembership is one organization of the caller.
type OrgMembership struct {
	Name          string   `json:"name"`
	Roles         []string `json:"roles"`
	ArgoCDURL     string   `json:"argocdUrl,omitempty"`
	RepositoryURL string   `json:"repositoryUrl,omitempty"`
}

// Organization returns a raw read model of one organization.
func (r Read) Organization(ctx context.Context, org, model string) (json.RawMessage, error) {
	var out json.RawMessage
	err := r.Do(ctx, http.MethodGet, "/v1/organizations/"+PathEscape(org)+"/"+model, nil, nil, &out)
	return out, err
}
