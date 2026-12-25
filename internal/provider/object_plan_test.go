// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

const poolAddress = "bigipcontrol_ltm_pool.web"

// poolLab is a device with one shared pool, and a journal that each provider
// process of a test opens again.
type poolLab struct {
	*native.FixtureDevice
	journal string
	// loseCommit drops the reply of the next commit after its effect.
	loseCommit atomic.Bool
	// refuseCommit answers the next commit with a refusal and no effect.
	refuseCommit atomic.Bool
}

func newPoolLab(t *testing.T) *poolLab {
	t.Helper()
	device, err := native.NewFixturePool("/P/shared", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { device.Close() })
	return &poolLab{FixtureDevice: device, journal: t.TempDir()}
}

func (lab *poolLab) factories(t *testing.T) map[string]func() (tfprotov6.ProviderServer, error) {
	exchange := transport.ExchangeFunc(func(ctx context.Context, request *transport.Request) (*transport.Response, error) {
		if request.Method == "PATCH" && strings.HasPrefix(request.Target, "/mgmt/tm/transaction/") &&
			lab.refuseCommit.CompareAndSwap(true, false) {
			return &transport.Response{Status: 400, Header: http.Header{"Content-Type": {"application/json"}},
				Body: []byte(`{"code":400,"message":"the fixture refused the commit"}`)}, nil
		}
		reply, err := lab.Send(ctx, request)
		if err == nil && request.Method == "PATCH" && strings.HasPrefix(request.Target, "/mgmt/tm/transaction/") &&
			lab.loseCommit.CompareAndSwap(true, false) {
			return nil, fmt.Errorf("fixture disconnected after applying the commit")
		}
		return reply, err
	})
	return map[string]func() (tfprotov6.ProviderServer, error){
		"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
			open: func(ctx context.Context, _ configuration) (*client, error) {
				opened, err := openFixtureClient(ctx, lab.journal, exchange, false)
				if err == nil {
					t.Cleanup(func() { opened.adaptor.Close() })
				}
				return opened, err
			},
		}),
	}
}

func (lab *poolLab) config(body string) string {
	return fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint  = "fixture"
  authority = "edge"
  username  = "test"
  journal   = %q
}
%s`, lab.journal, body)
}

func (lab *poolLab) pool(name, fields string) string {
	return lab.config(fmt.Sprintf(`
resource "bigipcontrol_ltm_pool" "web" {
  name = %q
  accept_irreversible = true
  %s
}
`, name, fields))
}

func (lab *poolLab) commits(want int) tf.TestCheckFunc {
	return func(*terraform.State) error {
		if got := lab.Commits(); got != want {
			return fmt.Errorf("the device has %d commits, want %d", got, want)
		}
		return nil
	}
}

// exists checks the device, not the state.
func (lab *poolLab) exists(t *testing.T, name string, want bool) tf.TestCheckFunc {
	return func(*terraform.State) error {
		observed, view, err := fixtureClient(t, t.TempDir(), lab, false).readObject(context.Background(), "ltm/pool", name)
		if err != nil {
			return err
		}
		if view != nil {
			view.Close()
		}
		if (observed != nil) != want {
			return fmt.Errorf("%s exists = %v, want %v", name, observed != nil, want)
		}
		return nil
	}
}

func action(kind plancheck.ResourceActionType) tf.ConfigPlanChecks {
	return tf.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(poolAddress, kind)}}
}

func TestReplacementByNameDeletesTheEarlierObject(t *testing.T) {
	lab := newPoolLab(t)
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: lab.pool("/P/first", ""), Check: lab.commits(1)},
			{
				Config:           lab.pool("/P/second", ""),
				ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate),
				Check: tf.ComposeAggregateTestCheckFunc(lab.commits(3), lab.exists(t, "/P/first", false), lab.exists(t, "/P/second", true),
					tf.TestCheckResourceAttr(poolAddress, "id", "edge:/P/second")),
			},
			{Config: lab.pool("/P/second", ""), PlanOnly: true},
			{
				Config:           lab.pool("/P/third", "lifecycle { create_before_destroy = true }"),
				ConfigPlanChecks: action(plancheck.ResourceActionCreateBeforeDestroy),
				Check:            tf.ComposeAggregateTestCheckFunc(lab.commits(5), lab.exists(t, "/P/second", false), lab.exists(t, "/P/third", true)),
			},
			{Config: lab.pool("/P/third", ""), PlanOnly: true},
		},
	})
}

// A forced replacement keeps the name, so the create has the same content and
// the same absent baseline as the first create.
func TestReplacementWithTheSameNameMakesTheObjectAgain(t *testing.T) {
	lab := newPoolLab(t)
	config := func(revision string) string {
		return lab.pool("/P/first", "lifecycle { replace_triggered_by = [terraform_data.revision] }") +
			fmt.Sprintf("resource \"terraform_data\" \"revision\" { input = %q }\n", revision)
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: config("a"), Check: lab.commits(1)},
			{
				Config:           config("b"),
				ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate),
				Check:            tf.ComposeAggregateTestCheckFunc(lab.commits(3), lab.exists(t, "/P/first", true)),
			},
			{Config: config("b"), PlanOnly: true},
			{Config: config("c"), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(5), lab.exists(t, "/P/first", true))},
		},
	})
}

func TestCreateAfterDestroySendsANewRequest(t *testing.T) {
	lab := newPoolLab(t)
	for round := 1; round <= 2; round++ {
		tf.UnitTest(t, tf.TestCase{
			ProtoV6ProviderFactories: lab.factories(t),
			Steps: []tf.TestStep{{Config: lab.pool("/P/first", ""),
				Check: tf.ComposeAggregateTestCheckFunc(lab.commits(2*round-1), lab.exists(t, "/P/first", true))}},
		})
	}
	if lab.Commits() != 4 {
		t.Fatalf("two creates and two deletes made %d commits", lab.Commits())
	}
}

// Each half of a replacement can lose its reply. The next apply settles the
// half from the journal and sends only what remains.
func TestReplacementRecoversEachLostReply(t *testing.T) {
	lost := regexp.MustCompile("Durable run run-")
	t.Run("delete", func(t *testing.T) {
		lab := newPoolLab(t)
		second := lab.pool("/P/second", "")
		tf.UnitTest(t, tf.TestCase{
			ProtoV6ProviderFactories: lab.factories(t),
			Steps: []tf.TestStep{
				{Config: lab.pool("/P/first", "")},
				{Config: second, PreConfig: func() { lab.loseCommit.Store(true) }, ExpectError: lost},
				{Config: second, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(3),
					lab.exists(t, "/P/first", false), lab.exists(t, "/P/second", true))},
				{Config: second, PlanOnly: true},
			},
		})
	})
	t.Run("create", func(t *testing.T) {
		lab := newPoolLab(t)
		config := lab.pool("/P/first", "")
		tf.UnitTest(t, tf.TestCase{
			ProtoV6ProviderFactories: lab.factories(t),
			Steps: []tf.TestStep{
				{Config: config, PreConfig: func() { lab.loseCommit.Store(true) }, ExpectError: lost},
				{Config: config, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(1), lab.exists(t, "/P/first", true))},
				{Config: config, PlanOnly: true},
			},
		})
	})
}

// A run that ended with no change leaves the plan right, so the next apply needs a run of its own.
func TestAChangeThatTheDeviceRefusedIsTriedAgain(t *testing.T) {
	lab := newPoolLab(t)
	first, second := lab.pool("/P/first", "load_balancing_mode = \"ratio-member\""),
		lab.pool("/P/first", "load_balancing_mode = \"least-connections-member\"")
	refused := regexp.MustCompile("bigip.rest.400")
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: first, PreConfig: func() { lab.refuseCommit.Store(true) }, ExpectError: refused},
			{Config: first, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(1), lab.exists(t, "/P/first", true))},
			{Config: second, PreConfig: func() { lab.refuseCommit.Store(true) }, ExpectError: refused},
			{Config: second, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(2),
				tf.TestCheckResourceAttr(poolAddress, "load_balancing_mode", "least-connections-member"))},
			{Config: second, PlanOnly: true},
		},
	})
}

// A member that somebody else made stays, after an import and after a refresh.
func TestAnEntryOfSomebodyElseIsNotRemoved(t *testing.T) {
	device, err := native.NewFixturePool("/P/shared", []native.FixtureMember{{Name: "/P/web1:80", Ratio: 2}, {Name: "/P/web2:80", Ratio: 1}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { device.Close() })
	lab := &poolLab{FixtureDevice: device, journal: t.TempDir()}
	alone := lab.pool("/P/shared", `load_balancing_mode = "ratio-member"`)
	member := func(ratio int) string {
		return lab.pool("/P/shared", fmt.Sprintf("load_balancing_mode = \"ratio-member\"\n members {\n name = \"/P/web1:80\"\n ratio = %d\n }", ratio))
	}
	ours := func(want int64) tf.TestCheckFunc {
		return func(*terraform.State) error {
			if ratio, ok := lab.Ratio("/P/shared", "/P/web1:80"); !ok || ratio != want {
				return fmt.Errorf("the member has ratio %d, want %d", ratio, want)
			}
			return nil
		}
	}
	theirs := func(*terraform.State) error {
		if ratio, ok := lab.Ratio("/P/shared", "/P/web2:80"); !ok || ratio != 1 {
			return fmt.Errorf("the other member has ratio %d, present %v", ratio, ok)
		}
		return nil
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: alone, ResourceName: poolAddress, ImportState: true, ImportStateId: "/P/shared", ImportStatePersist: true},
			{Config: alone, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(1), theirs)},
			{Config: alone, PlanOnly: true},
			{Config: member(5), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(2), theirs, ours(5),
				tf.TestCheckResourceAttr(poolAddress, "members.#", "1"))},
			// The configured ratio stays, and is not planned as the default.
			{Config: member(5), PlanOnly: true},
			{Config: member(7), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(3), theirs, ours(7))},
			{Config: member(7), PlanOnly: true},
		},
	})
}

func TestTheEntriesOfAPoolComeAndGo(t *testing.T) {
	device, err := native.NewFixturePool("/P/shared", []native.FixtureMember{{Name: "/P/web1:80", Ratio: 2}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { device.Close() })
	lab := &poolLab{FixtureDevice: device, journal: t.TempDir()}
	member := func(name string, ratio string) string {
		return fmt.Sprintf("\n members {\n name = %q\n ratio = %s\n }", name, ratio)
	}
	config := func(members ...string) string {
		return lab.pool("/P/shared", "load_balancing_mode = \"ratio-member\""+strings.Join(members, ""))
	}
	ratios := func(want map[string]int64) tf.TestCheckFunc {
		return func(*terraform.State) error {
			for _, name := range []string{"/P/web1:80", "/P/web2:80", "/P/web3:80"} {
				ratio, present := lab.Ratio("/P/shared", name)
				if wanted, ok := want[name]; ok != present || ratio != wanted {
					return fmt.Errorf("%s has ratio %d, present %v, want %d, %v", name, ratio, present, wanted, ok)
				}
			}
			return nil
		}
	}
	two, three := member("/P/web2:80", "5"), member("/P/web3:80", "7")
	source := "resource \"terraform_data\" \"ratio\" { input = 9 }\n"
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: config(), ResourceName: poolAddress, ImportState: true, ImportStateId: "/P/shared", ImportStatePersist: true},
			{Config: config(two, three), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(1),
				ratios(map[string]int64{"/P/web1:80": 2, "/P/web2:80": 5, "/P/web3:80": 7}),
				tf.TestCheckResourceAttr(poolAddress, "members.#", "2"),
				tf.TestMatchResourceAttr(poolAddress, "preview", regexp.MustCompile("/P/web2:80")))},
			{Config: config(two, three), PlanOnly: true},
			// One leaves the configuration. The one that Terraform never had stays.
			{Config: config(two), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(2),
				ratios(map[string]int64{"/P/web1:80": 2, "/P/web2:80": 5}),
				tf.TestMatchResourceAttr(poolAddress, "preview", regexp.MustCompile("/P/web3:80")))},
			{Config: config(two), PlanOnly: true},
			// A lost reply does not add the entry again.
			{PreConfig: func() { lab.loseCommit.Store(true) }, Config: config(two, three), ExpectError: regexp.MustCompile("Apply BIG-IP object")},
			{Config: config(two, three), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(3),
				ratios(map[string]int64{"/P/web1:80": 2, "/P/web2:80": 5, "/P/web3:80": 7}))},
			{Config: config(), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(4), ratios(map[string]int64{"/P/web1:80": 2}))},
			{Config: config(member("/P/web2:80", "terraform_data.ratio.output")) + source, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(5),
				ratios(map[string]int64{"/P/web1:80": 2, "/P/web2:80": 9}))},
			{Config: config(member("/P/web2:80", "terraform_data.ratio.output")) + source, PlanOnly: true},
		},
	})
}

func TestANewPoolCanHaveEntries(t *testing.T) {
	lab := newPoolLab(t)
	config := lab.pool("/P/first", "load_balancing_mode = \"ratio-member\"\n members {\n name = \"/P/web2:80\"\n ratio = 5\n }")
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: config, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(1), func(*terraform.State) error {
				if ratio, ok := lab.Ratio("/P/first", "/P/web2:80"); !ok || ratio != 5 {
					return fmt.Errorf("the member has ratio %d, present %v", ratio, ok)
				}
				return nil
			})},
			{Config: config, PlanOnly: true},
		},
	})
}

func TestAnInputFromAnotherResourceIsPreviewedDuringApply(t *testing.T) {
	lab := newPoolLab(t)
	config := func(text string) string {
		return lab.pool("/P/first", "load_balancing_mode = terraform_data.source.output") +
			fmt.Sprintf("resource \"terraform_data\" \"source\" { input = %q }\n", text)
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{
				Config: config("ratio-member"),
				ConfigPlanChecks: tf.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectUnknownValue(poolAddress, tfjsonpath.New("preview")),
				}},
				Check: tf.ComposeAggregateTestCheckFunc(lab.commits(1), tf.TestCheckResourceAttr(poolAddress, "load_balancing_mode", "ratio-member"),
					tf.TestMatchResourceAttr(poolAddress, "preview", regexp.MustCompile("ratio-member"))),
			},
			{Config: config("least-connections-member"), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(2), tf.TestCheckResourceAttr(poolAddress, "load_balancing_mode", "least-connections-member"))},
			{Config: config("least-connections-member"), PlanOnly: true},
		},
	})
}

func TestANameFromAnotherResourceIsPreviewedDuringApply(t *testing.T) {
	lab := newPoolLab(t)
	config := func(name string) string {
		return lab.config(fmt.Sprintf(`
resource "terraform_data" "name" { input = %q }
resource "bigipcontrol_ltm_pool" "web" {
  name                = terraform_data.name.output
  accept_irreversible = true
}
`, name))
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: config("/P/first"), Check: lab.commits(1)},
			{Config: config("/P/second"), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(3),
				lab.exists(t, "/P/first", false), lab.exists(t, "/P/second", true))},
			{Config: config("/P/shared"), ExpectError: regexp.MustCompile("Import it into Terraform"), Check: lab.commits(3)},
		},
	})
}

// An attribute that leaves the configuration goes back to its default. An
// attribute that was never configured keeps the value of the device.
func TestARemovedAttributeGoesBackToItsDefault(t *testing.T) {
	lab := newPoolLab(t)
	mode := func(want string) tf.TestCheckFunc {
		return func(*terraform.State) error {
			observed, view, err := fixtureClient(t, t.TempDir(), lab, false).readObject(context.Background(), "ltm/pool", "/P/first")
			if err != nil {
				return err
			}
			defer view.Close()
			value, _ := observed.Field("load-balancing-mode")
			if got, _ := value.Value.Text(); got != want {
				return fmt.Errorf("the device has the mode %q, want %q", got, want)
			}
			return nil
		}
	}
	change := func() {
		ctx := context.Background()
		device, err := fixtureClient(t, t.TempDir(), lab, false).adaptor.Device("edge")
		if err != nil {
			t.Fatal(err)
		}
		defer device.Close()
		tx, err := device.Transaction("")
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Close()
		err = tx.Set(native.Key{Kind: "ltm/pool", Name: "/P/first"}, []string{"load-balancing-mode"}, native.Text("least-connections-member"))
		if err != nil {
			t.Fatal(err)
		}
		outcome, err := tx.Commit(ctx)
		if err != nil {
			t.Fatal(err)
		}
		outcome.Close()
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: lab.pool("/P/first", `load_balancing_mode = "ratio-member"`), Check: mode("ratio-member")},
			{Config: lab.pool("/P/first", ""), Check: mode("round-robin")},
			{Config: lab.pool("/P/first", ""), PlanOnly: true},
			{Config: lab.pool("/P/first", ""), PreConfig: change, Check: mode("least-connections-member")},
			{Config: lab.pool("/P/first", ""), PlanOnly: true},
		},
	})
}

func TestAnIrreversibleLayerNeedsKnownInputs(t *testing.T) {
	lab := newPoolLab(t)
	config := func(accept bool) string {
		return lab.config(fmt.Sprintf(`
resource "terraform_data" "document" { input = %q }
resource "bigipcontrol_workload" "checkout" {
  name                = "checkout"
  placement           = { edge = "edge" }
  document            = terraform_data.document.output
  accept_irreversible = %v
}
`, application, accept))
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: config(true), ExpectError: regexp.MustCompile("accept_irreversible needs a preview")},
			{Config: config(false), Check: tf.ComposeAggregateTestCheckFunc(lab.commits(1), lab.exists(t, "/P/backend", true))},
			{Config: config(false), PlanOnly: true},
		},
	})
}

func TestAnAcceptedConfigSyncNeedsAKnownIntent(t *testing.T) {
	lab := newPoolLab(t)
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{{
			Config: lab.config(`
resource "terraform_data" "intent" { input = "{}" }
resource "bigipcontrol_config_sync" "edge" {
  request_id            = "edge-push"
  accept_receiving_save = true
  intent                = terraform_data.intent.output
}`),
			ExpectError: regexp.MustCompile("accept_receiving_save needs a preview in the plan"),
		}},
	})
}

// Some options of an entry are only for a new entry. They never replace the object.
func TestANewEntryDoesNotReplaceItsObject(t *testing.T) {
	device, err := native.NewFixturePool("/P/shared", []native.FixtureMember{{Name: "/P/web1:80", Ratio: 2}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { device.Close() })
	lab := &poolLab{FixtureDevice: device, journal: t.TempDir()}
	config := func(members ...string) string {
		text := "load_balancing_mode = \"ratio-member\""
		for _, member := range members {
			text += "\n members {\n " + member + "\n }"
		}
		return lab.pool("/P/shared", text)
	}
	update := tf.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
		plancheck.ExpectResourceAction(poolAddress, plancheck.ResourceActionUpdate)}}
	theirs := func(*terraform.State) error {
		if ratio, ok := lab.Ratio("/P/shared", "/P/web1:80"); !ok || ratio != 2 {
			return fmt.Errorf("the member of somebody else has ratio %d, present %v", ratio, ok)
		}
		return nil
	}
	two, three := "name = \"/P/web2:80\"\n address = \"192.0.2.2\"", "name = \"/P/web3:80\"\n address = \"192.0.2.3\""
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: lab.factories(t),
		Steps: []tf.TestStep{
			{Config: config(), ResourceName: poolAddress, ImportState: true, ImportStateId: "/P/shared", ImportStatePersist: true},
			{Config: config(two), ConfigPlanChecks: update, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(1), theirs)},
			{Config: config(two), PlanOnly: true},
			{Config: config(two, three), ConfigPlanChecks: update, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(2), theirs)},
			{Config: config(three), ConfigPlanChecks: update, Check: tf.ComposeAggregateTestCheckFunc(lab.commits(3), theirs)},
			{Config: config(three), PlanOnly: true},
			{Config: config(strings.Replace(three, "192.0.2.3", "192.0.2.4", 1)), ExpectError: regexp.MustCompile("bigip")},
		},
	})
}

// An option that only a new object can have is in the state after an import. A
// configuration that omits it leaves the object alone. Only another value in
// the configuration asks for a replacement.
func TestAnImportWithoutACreateOnlyOptionIsNotReplaced(t *testing.T) {
	exchange := transport.ExchangeFunc(func(_ context.Context, request *transport.Request) (*transport.Response, error) {
		target, _, _ := strings.Cut(request.Target, "?")
		switch {
		case request.Method != "GET":
			return nil, fmt.Errorf("the plan sent %s %s", request.Method, target)
		case target == "/mgmt/tm/ltm/node/~P~web1":
			return &transport.Response{Status: 200, Body: []byte(`{"kind":"tm:ltm:node:nodestate","name":"web1","fullPath":"/P/web1",
				"generation":3,"address":"192.0.2.10","ratio":1,"description":"one"}`)}, nil
		case target == "/mgmt/tm/sys/version":
			return &transport.Response{Status: 200, Body: []byte(`{"entries":{"local":{"nestedStats":{"entries":{
				"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}}}}}}`)}, nil
		}
		return &transport.Response{Status: 404, Body: []byte(`{"code":404,"message":"not found"}`)}, nil
	})
	opened := fixtureClient(t, t.TempDir(), exchange, true)
	const node = "bigipcontrol_ltm_node.web"
	config := func(fields string) string {
		return `
provider "bigipcontrol" {
  endpoint  = "fixture"
  authority = "edge"
  username  = "test"
  journal   = "unused"
}
resource "bigipcontrol_ltm_node" "web" {
  name = "/P/web1"
  accept_irreversible = true
` + fields + "\n}\n"
	}
	plan := func(fields string, action plancheck.ResourceActionType) tf.TestStep {
		return tf.TestStep{Config: config(fields), PlanOnly: true, ExpectNonEmptyPlan: true, ConfigPlanChecks: tf.ConfigPlanChecks{
			PostApplyPreRefresh: []plancheck.PlanCheck{plancheck.ExpectResourceAction(node, action)}}}
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: config(`description = "one"`), ResourceName: node, ImportState: true, ImportStateId: "/P/web1", ImportStatePersist: true},
			plan(`description = "two"`, plancheck.ResourceActionUpdate),
			plan(`address = "192.0.2.11"`, plancheck.ResourceActionReplace),
			// The device of this test takes no write, so Terraform forgets the node.
			{Config: strings.SplitAfter(config(""), "}\n")[0] + "removed {\n from = " + node + "\n lifecycle {\n destroy = false\n }\n}\n"},
		},
	})
}

// Only the device fills the certificates of a bundle. The first apply after an
// import keeps all of them in the state, and the next plan is empty.
func TestAReadOnlyCollectionComesFromTheDevice(t *testing.T) {
	const target = "/mgmt/tm/sys/file/ssl-cert/~P~web.crt"
	const entry = `{"kind":"tm:sys:file:ssl-cert:bundle-certificates:bundle-certificatesstate","name":"%s","fullPath":"%[1]s",
		"subject":"CN=%[1]s","issuer":"CN=example","keyType":"rsa-public","certificateKeySize":2048,"expirationDate":1800663412}`
	entries := fmt.Sprintf(entry, "one") + "," + fmt.Sprintf(entry, "two")
	exchange := transport.ExchangeFunc(func(_ context.Context, request *transport.Request) (*transport.Response, error) {
		path, _, _ := strings.Cut(request.Target, "?")
		switch {
		case request.Method != "GET":
			return nil, fmt.Errorf("the apply sent %s %s", request.Method, path)
		case path == target:
			return &transport.Response{Status: 200, Body: []byte(`{"kind":"tm:sys:file:ssl-cert:ssl-certstate","name":"web.crt","fullPath":"/P/web.crt",
				"generation":3,"subject":"CN=one","issuer":"CN=example","keyType":"rsa-public","certificateKeySize":2048,"expirationDate":1800663412,
				"bundleCertificatesReference":{"isSubcollection":true,"items":[` + entries + `]}}`)}, nil
		case path == target+"/bundle-certificates":
			return &transport.Response{Status: 200, Body: []byte(`{"items":[` + entries + `]}`)}, nil
		case path == "/mgmt/tm/sys/version":
			return &transport.Response{Status: 200, Body: []byte(`{"entries":{"local":{"nestedStats":{"entries":{
				"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}}}}}}`)}, nil
		}
		return &transport.Response{Status: 404, Body: []byte(`{"code":404,"message":"not found"}`)}, nil
	})
	opened := fixtureClient(t, t.TempDir(), exchange, false)
	const certificate = "bigipcontrol_sys_file_ssl_cert.web"
	provider := `
provider "bigipcontrol" {
  endpoint  = "fixture"
  authority = "edge"
  username  = "test"
  journal   = "unused"
}
`
	config := provider + `resource "bigipcontrol_sys_file_ssl_cert" "web" {
  name = "/P/web.crt"
  accept_irreversible = true
}
`
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: config, ResourceName: certificate, ImportState: true, ImportStateId: "/P/web.crt", ImportStatePersist: true},
			{Config: config, Check: tf.TestCheckResourceAttr(certificate, "bundle_certificates.#", "2")},
			{Config: config, PlanOnly: true},
			// The device of this test takes no write, so Terraform forgets the certificate.
			{Config: provider + "removed {\n from = " + certificate + "\n lifecycle {\n destroy = false\n }\n}\n"},
		},
	})
}
