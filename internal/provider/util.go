package provider

import (
	"encoding/json"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"sync"
)

// jsonMarshalSorted renders v as JSON; encoding/json sorts map keys, which
// keeps the output stable between refreshes.
func jsonMarshalSorted(v any) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}

var kindsOnce sync.Once

// HasKube reports whether a cluster connection is configured or injected.
func (c *Clients) HasKube(cl Cluster) bool {
	if c.kube[cl] != nil {
		return true
	}
	if cl == Management {
		return c.mgmtConn.Configured()
	}
	return c.ocConn.Configured()
}

func pathRoot(name string) path.Path { return path.Root(name) }
