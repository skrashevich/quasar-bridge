package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

// Only the host CLI reads this short-lived file. It is never served by HTTP.
// The in-memory challenge is authoritative, including after a restart.
type localPluginApproval struct {
	PluginID   string    `json:"plugin_id"`
	Ref        string    `json:"ref"`
	PlanID     string    `json:"plan_id"`
	Operation  string    `json:"operation"`
	Repository string    `json:"repository"`
	Version    string    `json:"version"`
	Digest     string    `json:"sha256"`
	Expires    time.Time `json:"expires"`
	Code       int       `json:"code"`
}

func showLocalApproval(path string) error {
	data, info, err := localfile.Read(path+".plugin-approval", localfile.NoFollow, 4096)
	var a localPluginApproval
	if err != nil || info.Mode().Perm()&0077 != 0 || json.Unmarshal(data, &a) != nil || !time.Now().Before(a.Expires) {
		return errors.New("Нет действующего локального запроса. Запросите код на устройстве через панель.")
	}
	fmt.Printf("План %q · %q · %q · %q · %q v%q\nSHA-256 %q\nРасширения выполняются с правами Quasar Bridge. Проверьте источник и план в панели.\nКод подтверждения %d\n", a.PlanID, a.Operation, a.Repository, a.Ref, a.PluginID, a.Version, a.Digest, a.Code)
	return nil
}

func (p *pluginPanel) challenge(ctx context.Context, token string, plan *pendingInstall, local bool) (commandTicket, error) {
	edit := commandEdit{Action: "plugin", ID: plan.ID}
	if !local {
		return p.c.approvals.begin(ctx, p.c.path, token, edit)
	}
	edit.Action = "plugin-local"
	return p.c.approvals.beginWith(ctx, p.c.path, token, edit, func(_ context.Context, code int) error {
		path := p.c.path + ".plugin-approval"
		pkg := plan.Item.Package
		ref := pkg.Pin.Tag
		if pkg.Pin.Commit != "" {
			ref = pkg.Pin.Commit + "/" + pkg.Pin.Path
		}
		data, err := json.Marshal(localPluginApproval{PluginID: pkg.Manifest.ID, Ref: ref, PlanID: plan.ID, Operation: plan.Operation, Repository: pkg.Pin.Repository, Version: pkg.Manifest.Version, Digest: pkg.Artifact.SHA256, Expires: time.Now().Add(codeLifetime), Code: code})
		if err != nil {
			return err
		}
		if err = writeConfiguration(path, data, 0600); err != nil {
			return err
		}
		time.AfterFunc(codeLifetime, func() {
			a := &p.c.approvals
			a.mu.Lock()
			defer a.mu.Unlock()
			var saved localPluginApproval
			contents, _, err := localfile.Read(path, localfile.NoFollow, 4096)
			if err == nil && json.Unmarshal(contents, &saved) == nil && saved.PlanID == plan.ID && saved.Code == code {
				os.Remove(path)
			}
		})
		return nil
	})
}

func (p *pluginPanel) cancelChallenge(token, id string) {
	a := &p.c.approvals
	a.mu.Lock()
	defer a.mu.Unlock()
	if ch := a.pending; ch != nil && ch.session == token && ch.edit.ID == id {
		if ch.edit.Action == "plugin-local" {
			os.Remove(p.c.path + ".plugin-approval")
		}
		a.pending = nil
	}
}
