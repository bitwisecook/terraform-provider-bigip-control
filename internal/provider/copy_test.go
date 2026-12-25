// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const (
	portal = "/P/portal"
	site   = "/P/vs"
)

// switchedLab is a device on which another program changed an Access policy
// through a copy, so the virtual server has the copy in place of the profile.
func switchedLab(t *testing.T) (*poolLab, string) {
	t.Helper()
	if !syntheticRecords {
		t.Skip("the switch needs the fixture library")
	}
	lab := newPoolLab(t)
	if err := lab.AddPortal(portal); err != nil {
		t.Fatal(err)
	}
	if err := lab.Serve(site, portal); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	opened := fixtureClient(t, t.TempDir(), lab, false)
	device, err := opened.adaptor.Device("edge")
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	tx, err := device.Transaction("")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	profile, err := device.Key("apm/profile/access", portal)
	if err != nil {
		t.Fatal(err)
	}
	item, err := device.Key("apm/policy/policy-item", portal+"_ent")
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{tx.Set(item, []string{"caption"}, native.Text("Begin")), tx.Activation(profile, "copy"),
		tx.AcceptIrreversible()} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	attached := lab.profiles(t)
	for _, name := range attached {
		if copyOf("ltm/virtual/profiles", portal, []string{name}) != "" {
			return lab, name
		}
	}
	t.Fatalf("the switch left the profiles %v", attached)
	return nil, ""
}

func (lab *poolLab) profiles(t *testing.T) []string {
	t.Helper()
	observed, view, err := fixtureClient(t, t.TempDir(), lab, false).readObject(context.Background(), "ltm/virtual", site)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	var names []string
	for _, part := range observed.Parts() {
		if part.Observation.Key().Kind == "ltm/virtual/profiles" {
			names = append(names, entryName(part))
		}
	}
	return names
}

func TestAnAttachedCopyIsNotADifference(t *testing.T) {
	lab, copied := switchedLab(t)
	virtual := func(entries string) string {
		return lab.config(fmt.Sprintf(`
resource "bigipcontrol_ltm_virtual" "site" {
  name = %q
  accept_irreversible = true
  profiles { name = "/Common/http" }
  %s
}
`, site, entries))
	}
	withPortal := virtual(fmt.Sprintf("profiles { name = %q }", portal))
	attached := func(want bool) tf.TestCheckFunc {
		return func(*terraform.State) error {
			if got := strings.Contains(strings.Join(lab.profiles(t), " "), copied); got != want {
				return fmt.Errorf("the copy is attached: %t, want %t", got, want)
			}
			return nil
		}
	}
	const address = "bigipcontrol_ltm_virtual.site"
	tf.UnitTest(t, tf.TestCase{ProtoV6ProviderFactories: lab.factories(t), Steps: []tf.TestStep{
		{Config: withPortal, ResourceName: address, ImportState: true, ImportStateId: site, ImportStatePersist: true},
		{Config: withPortal, Check: attached(true)},
		{Config: withPortal, PlanOnly: true},
		// The removal of the entry detaches the copy.
		{Config: virtual(""), Check: attached(false)},
		{Config: lab.config("removed {\n from = " + address + "\n lifecycle {\n destroy = false\n }\n}\n")},
	}})
}

func TestADestroyDoesNotLeaveACopyBehind(t *testing.T) {
	lab, copied := switchedLab(t)
	config := lab.config(fmt.Sprintf(`
resource "bigipcontrol_apm_profile_access" "portal" {
  name = %q
  accept_irreversible = true
}
`, portal))
	const address = "bigipcontrol_apm_profile_access.portal"
	tf.UnitTest(t, tf.TestCase{ProtoV6ProviderFactories: lab.factories(t), Steps: []tf.TestStep{
		{Config: config, ResourceName: address, ImportState: true, ImportStateId: portal, ImportStatePersist: true},
		{Config: config},
		{Config: config, PlanOnly: true},
		{Config: config, Destroy: true, ExpectError: regexp.MustCompile(regexp.QuoteMeta(copied))},
		{Config: lab.config("removed {\n from = " + address + "\n lifecycle {\n destroy = false\n }\n}\n")},
	}})
}

func TestOnlyOneCopyOfAProfileCounts(t *testing.T) {
	const kind, one, two = "ltm/virtual/profiles", "/P/portal_g0123456789ab", "/P/portal_gba9876543210"
	for _, test := range []struct {
		kind  string
		names []string
		want  string
	}{
		{kind, []string{"/Common/http", one}, one},
		{kind, []string{portal, one}, ""},
		{kind, []string{one, two}, ""},
		{kind, []string{"/P/portal_guest", "/P/portal2_g0123456789ab"}, ""},
		{"ltm/pool/members", []string{one}, ""},
	} {
		if got := copyOf(test.kind, portal, test.names); got != test.want {
			t.Errorf("copyOf(%s, %v) = %q, want %q", test.kind, test.names, got, test.want)
		}
	}
}
