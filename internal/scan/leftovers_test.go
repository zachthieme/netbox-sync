package scan

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/zachthieme/netbox-sync/internal/netbox"
)

// An AP moved and its new address was recorded, but deleting the old one failed.
func TestLeftoversAreDeleted(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	ip := func(id int, addr string, tags ...string) obj {
		var ts []any
		for _, t := range tags {
			ts = append(ts, obj{"slug": t})
		}
		return obj{"id": id, "address": addr, "tags": ts}
	}
	ipObjs := map[int]obj{
		17: ip(17, "10.0.0.207/24", "observed"),  // the old one
		18: ip(18, "10.0.0.209/24", "observed"),  // in use
		19: ip(19, "10.0.0.50/24"),               // recorded by hand
		20: ip(20, "10.0.0.60/24", "discovered"), // a client no device claims
		21: ip(21, "10.0.40.2/24"),               // recorded by hand, in use
	}
	nb := netbox.New(srv.URL, "t", "")
	(&Scanner{NB: nb}).leftovers(t.Context(), ipObjs, map[int]NBDevice{18: {ID: 1}, 21: {ID: 2}})
	if want := []string{"DELETE /api/ipam/ip-addresses/17/"}; nb.Err() != nil || !slices.Equal(sent, want) {
		t.Errorf("sent %q, want %q (%v)", sent, want, nb.Err())
	}
	if _, there := ipObjs[17]; there || len(ipObjs) != 4 {
		t.Errorf("the copy should lose only the deleted one: %v", ipObjs)
	}
}
