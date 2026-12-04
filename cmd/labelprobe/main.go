// labelprobe: diagnostic. Creates a throwaway scale set with the given labels,
// reads back what GitHub stored, then deletes it. Never touches other scale sets.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/bigbadbyte/runbox/internal/config"
	_ "github.com/bigbadbyte/runbox/internal/runtime/docker" // runner.runtime backends
	_ "github.com/bigbadbyte/runbox/internal/runtime/host"
)

func main() {
	cfgPath := flag.String("config", "/etc/runbox/config.yaml", "")
	labels := flag.String("labels", "self-hosted,linux,x64", "")
	flag.Parse()
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Println(err)
		os.Exit(2)
	}
	c, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
		GitHubConfigURL: cfg.URL,
		GitHubAppAuth:   scaleset.GitHubAppAuth{ClientID: cfg.App.ClientID, InstallationID: cfg.App.InstallationID, PrivateKey: cfg.App.PrivateKey},
		SystemInfo:      scaleset.SystemInfo{System: "runbox-labelprobe"},
	})
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if cur, err := c.GetRunnerScaleSet(ctx, 1, cfg.Name); err == nil && cur != nil {
		fmt.Printf("live %q (id %d) stored labels: %+v\n", cur.Name, cur.ID, cur.Labels)
	}
	name := fmt.Sprintf("labelprobe-%d", time.Now().Unix())
	ls := []scaleset.Label{{Name: name}}
	for _, l := range strings.Split(*labels, ",") {
		ls = append(ls, scaleset.Label{Name: l})
	}
	// Create with ONLY the name, then PATCH to add labels: mirrors the live path.
	created, err := c.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{Name: name, RunnerGroupID: 1, Labels: ls[:1]})
	if err != nil {
		fmt.Println("create:", err)
		os.Exit(1)
	}
	defer func() {
		err := c.DeleteRunnerScaleSet(context.Background(), created.ID)
		fmt.Println("deleted probe scale set", created.ID, "err:", err)
	}()
	fmt.Printf("create response labels: %+v\n", created.Labels)
	got, err := c.GetRunnerScaleSetByID(ctx, created.ID)
	if err != nil {
		fmt.Println("get:", err)
		return
	}
	fmt.Printf("stored labels (create):  %+v\n", got.Labels)

	// Same labels via PATCH on the probe, to compare with the update path.
	got.Labels = ls
	upd, err := c.UpdateRunnerScaleSet(ctx, created.ID, got)
	fmt.Printf("update response labels: %+v err=%v\n", func() any {
		if upd != nil {
			return upd.Labels
		}
		return nil
	}(), err)
	got2, _ := c.GetRunnerScaleSetByID(ctx, created.ID)
	if got2 != nil {
		fmt.Printf("stored labels (update):  %+v\n", got2.Labels)
	}
}
