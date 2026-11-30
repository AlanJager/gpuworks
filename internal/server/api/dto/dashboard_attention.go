package dto

import (
	"net/url"
	"strings"
)

// DashboardAttention is GET /dashboard/attention: the kinds of thing that
// need someone, each counted by the server with the filter of the list that
// shows exactly those things.
type DashboardAttention struct {
	// Items are the kinds with at least one thing, in a fixed order.
	Items []AttentionItem `json:"items"`
	// Total is the sum of the items' counts.
	Total int `json:"total"`
	// Unavailable are the codes of the kinds the server could not count this
	// time; such a kind is neither an item nor a zero.
	Unavailable []string `json:"unavailable"`
}

// AttentionItem is one kind of thing needing attention.
type AttentionItem struct {
	// Code names the kind (messages.Attention*); the console words it.
	Code  string `json:"code"`
	Count int    `json:"count"`
	// List is the collection the things are in (nodes, gpus, deployments,
	// providers, kube_clusters, slurm_clusters), and Filter the query
	// parameters its list API takes to list exactly them: that list's total
	// is Count.
	List   string     `json:"list"`
	Filter ListFilter `json:"filter"`
	// Objects are the things themselves, given on every item when Total is
	// at most the server's objects limit, and absent otherwise.
	Objects []AttentionObject `json:"objects,omitempty"`
}

// AttentionObject is one thing needing attention.
type AttentionObject struct {
	// ID is what the list's detail opens by: a node's or a cluster entry's
	// UUID, a card's UUID (empty for a card without one, which has no
	// detail), a deployment's or an account's id.
	ID   string `json:"id"`
	Name string `json:"name"`
	// ProviderID is the platform account a cluster entry was connected
	// from, under whose row it is listed; absent for every other thing.
	ProviderID *uint `json:"provider_id,omitempty"`
	// List is the object's own collection when it differs from the item's:
	// a cluster connected on its own is a row of the platforms page, and its
	// object says it is a kube_clusters or slurm_clusters entry.
	List string `json:"list,omitempty"`
}

// ListFilter is a list's filter as query parameters: each names one
// parameter and its alternatives, sent comma separated (state=a,b).
type ListFilter map[string][]string

// Values is the filter as the list's query parameters.
func (f ListFilter) Values() url.Values {
	out := url.Values{}
	for name, values := range f {
		out.Set(name, strings.Join(values, ","))
	}
	return out
}
