package provider

import (
	"context"
	"fmt"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
)

func show(name string, tx *native.Transaction, err error, ctx context.Context) {
	fmt.Println("==", name, "edit err:", err)
	if err := tx.Load(ctx); err != nil {
		fmt.Println("load", err)
		return
	}
	p, err := tx.Preview()
	if err != nil {
		fmt.Println("preview", err)
		return
	}
	fmt.Println("digest", p.Digest(), "ready", p.Ready())
	for _, c := range p.Changes() {
		fmt.Printf("  %+v\n", c)
	}
	for _, b := range p.Blockers() {
		fmt.Println("  blocker", b)
	}
	q, err := tx.Qualify(ctx)
	fmt.Println("qualify", err, q != nil && q.Ready())
}

func TestProbe(t *testing.T) {
	ctx := context.Background()
	lab, _ := native.NewFixturePool("/Common/web", []native.FixtureMember{{Name: "/Common/web1:80", Ratio: 2}})
	_ = lab.Serve("/Common/vs", "/Common/http")
	c, _ := native.Fixture(lab)
	a, _ := native.Open(ctx, native.Drivers{"dev": {native.RestDriver{Connection: c}}}, native.Providers{Journal: t.TempDir()})
	d, _ := a.Device("dev")
	vk, _ := d.Key("ltm/virtual", "/Common/vs")
	tx, _ := d.Transaction("")
	err := tx.Converge(vk, map[string]native.Value{"destination": native.Text("10.0.0.1:80"), "description": native.Text("d")}, nil)
	show("endpoint as text same", tx, err, ctx)
	tx, _ = d.Transaction("")
	err = tx.Converge(vk, map[string]native.Value{"destination": native.Text("10.0.0.2:80")}, nil)
	show("endpoint as text new", tx, err, ctx)
	tx, _ = d.Transaction("")
	err = tx.Converge(vk, map[string]native.Value{"enabled": native.Text("true")}, nil)
	show("flag as text", tx, err, ctx)
	pk, _ := d.Key("ltm/pool/members", "/Common/web3:80")
	fmt.Printf("part key %#v\n", pk)
	key, _ := d.Key("ltm/pool", "/Common/web")
	tx, _ = d.Transaction("")
	err = tx.Converge(key, map[string]native.Value{"members": native.List(native.Text("/Common/web1:80"), native.Text("/Common/web3:80"))}, nil)
	if err == nil {
		err = tx.Set(key, []string{"members", "/Common/web3:80", "ratio"}, native.Integer(4))
	}
	show("add member + ratio", tx, err, ctx)
	tx, _ = d.Transaction("tf-1")
	_ = tx.Set(key, []string{"members", "/Common/web1:80", "ratio"}, native.Integer(5))
	_ = tx.Load(ctx)
	st, _ := tx.Stored()
	fmt.Println(string(st))
	rt, err := d.Restore(st)
	fmt.Println("restore", err, rt.RequestID())
	_ = rt.SetOwner("x")
	err = rt.Set(key, []string{"description"}, native.Text("later"))
	show("restored plus edit", rt, err, ctx)
}
