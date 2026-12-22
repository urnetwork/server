package grafana

// default grafana dashboards for the urnetwork services,
// loaded into the grafana service with `bringyourctl grafana load-defaults`.
// the dashboards reference the provisioned datasource uids warp-loki and
// warp-mimir (see warp/grafana in the warp repo), and have stable uids so
// that loading is an idempotent upsert into the urnetwork folder.
//
// a dashboard tagged "public" (in its json tags) is additionally published as
// a grafana public dashboard (read-only, no login) at
// <grafanaUrl>/public-dashboards/<accessToken>. the tag is the source of
// truth: LoadDefaults publishes tagged dashboards, and deletes the share of
// every managed dashboard without the tag before uploading it, however that
// share was made (the grafana ui included). note grafana public dashboards do
// not support template variables, so public dashboards must use fixed queries.
// the warp go front serves a directory of the public dashboards at
// <env>-grafana.<domain>/stats and /stats.json (see warp/grafana/main.go).
//
// a dashboard tagged both "public" and "unlisted" is published the same way
// but left out of that directory: its view link works for whoever is given
// it, and LoadDefaults returns it marked Unlisted so the operator can pass the
// link on. "unlisted" without "public" has no effect

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server"
)

//go:embed dashboards/*.json
var dashboardsFs embed.FS

const FolderUid = "urnetwork"
const FolderTitle = "urnetwork"

// the dashboard tag that marks a dashboard for public (read-only, no login)
// sharing
const PublicTag = "public"

// the dashboard tag that, beside PublicTag, keeps a published dashboard out of
// the public directory (/stats and /stats.json). the dashboard is published
// all the same, and its view link works for whoever is given it
const UnlistedTag = "unlisted"

// a published public dashboard, returned by LoadDefaults.
// the public view url is <grafanaUrl>/public-dashboards/<AccessToken>
type PublicDashboard struct {
	Title       string
	Uid         string
	AccessToken string
	// tagged UnlistedTag: published, but not in the public directory, so its
	// link reaches only those it is given to
	Unlisted bool
}

// DefaultDashboard returns the json LoadDefaults uploads from the named file of
// dashboards, such as inference.json
func DefaultDashboard(name string) ([]byte, error) {
	return dashboardsFs.ReadFile("dashboards/" + name)
}

// LoadDefaults upserts the default dashboards into the grafana
// at grafanaUrl, in the urnetwork folder, and reconciles public dashboard
// sharing from the "public" tag.
// returns the loaded dashboard titles and the published public dashboards,
// the unlisted ones marked
func LoadDefaults(ctx context.Context, grafanaUrl string, username string, password string) ([]string, []PublicDashboard, error) {
	grafanaUrl = strings.TrimSuffix(grafanaUrl, "/")

	httpClient := server.NewHttpClient(30 * time.Second)

	// every call retries the load balancer's 429 (and 502-504 for GET); see grafanaSend
	do := func(method string, path string, requestBody any) (int, []byte, error) {
		var bodyJson []byte
		headers := map[string]string{}
		if requestBody != nil {
			var err error
			bodyJson, err = json.Marshal(requestBody)
			if err != nil {
				return 0, nil, err
			}
			headers["Content-Type"] = "application/json"
		}
		return grafanaSend(ctx, httpClient, method, grafanaUrl+path, username, password, bodyJson, headers, 1024*1024)
	}

	// ensure the folder
	statusCode, _, err := do("GET", fmt.Sprintf("/api/folders/%s", FolderUid), nil)
	if err != nil {
		return nil, nil, err
	}
	if statusCode == 404 {
		statusCode, responseBody, err := do("POST", "/api/folders", map[string]any{
			"uid":   FolderUid,
			"title": FolderTitle,
		})
		if err != nil {
			return nil, nil, err
		}
		if 400 <= statusCode {
			return nil, nil, errors.New(fmt.Sprintf("Could not create folder (%d): %s", statusCode, string(responseBody)))
		}
	} else if 400 <= statusCode {
		return nil, nil, errors.New(fmt.Sprintf("Could not read folder (%d).", statusCode))
	}

	entries, err := dashboardsFs.ReadDir("dashboards")
	if err != nil {
		return nil, nil, err
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)

	// a managed dashboard and whether it is tagged public, and unlisted
	type managedDashboard struct {
		uid      string
		title    string
		public   bool
		unlisted bool
	}

	titles := []string{}
	managed := []managedDashboard{}
	for _, name := range names {
		dashboardJson, err := dashboardsFs.ReadFile(fmt.Sprintf("dashboards/%s", name))
		if err != nil {
			return nil, nil, err
		}
		dashboard := map[string]any{}
		if err := json.Unmarshal(dashboardJson, &dashboard); err != nil {
			return nil, nil, errors.New(fmt.Sprintf("Could not parse %s (%s)", name, err))
		}
		// the id is per grafana instance. upsert by uid
		delete(dashboard, "id")
		uid, _ := dashboard["uid"].(string)
		publicDashboard := hasTag(dashboard, PublicTag)

		// Revoke an old share before uploading any new private content. A later
		// read, upload or reconciliation failure must not leave new panels public.
		if uid != "" && !publicDashboard {
			publicPath := fmt.Sprintf("/api/dashboards/uid/%s/public-dashboards/", uid)
			getStatus, getBody, err := do("GET", publicPath, nil)
			if err != nil {
				return nil, nil, err
			}
			if getStatus != 200 && getStatus != 404 {
				return nil, nil, errors.New(fmt.Sprintf("Could not read public dashboard for %s (%d): %s", uid, getStatus, string(getBody)))
			}
			if getStatus == 200 {
				var current struct {
					Uid string `json:"uid"`
				}
				if err := json.Unmarshal(getBody, &current); err != nil {
					return nil, nil, err
				}
				if current.Uid == "" {
					return nil, nil, errors.New(fmt.Sprintf("Could not identify existing public dashboard for %s", uid))
				}
				deletePath := fmt.Sprintf("/api/dashboards/uid/%s/public-dashboards/%s", uid, current.Uid)
				deleteStatus, deleteBody, err := do("DELETE", deletePath, nil)
				if err != nil {
					return nil, nil, err
				}
				if 400 <= deleteStatus {
					return nil, nil, errors.New(fmt.Sprintf("Could not unpublish %s (%d): %s", uid, deleteStatus, string(deleteBody)))
				}
			}
		}

		statusCode, responseBody, err := do("POST", "/api/dashboards/db", map[string]any{
			"dashboard": dashboard,
			"folderUid": FolderUid,
			"overwrite": true,
			"message":   "bringyourctl grafana load-defaults",
		})
		if err != nil {
			return nil, nil, err
		}
		if 400 <= statusCode {
			return nil, nil, errors.New(fmt.Sprintf("Could not load %s (%d): %s", name, statusCode, string(responseBody)))
		}

		title, _ := dashboard["title"].(string)
		titles = append(titles, title)

		managed = append(managed, managedDashboard{
			uid:      uid,
			title:    title,
			public:   publicDashboard,
			unlisted: hasTag(dashboard, UnlistedTag),
		})
	}

	// reconcile public dashboard sharing. the "public" tag is the source of
	// truth: publish tagged dashboards here; the shares of managed dashboards
	// without the tag were deleted above, before their upload. dashboards
	// outside this managed set are never touched
	public := []PublicDashboard{}
	for _, m := range managed {
		if m.uid == "" || !m.public {
			continue
		}
		publicPath := fmt.Sprintf("/api/dashboards/uid/%s/public-dashboards/", m.uid)

		getStatus, getBody, err := do("GET", publicPath, nil)
		if err != nil {
			return nil, nil, err
		}
		exists := getStatus == 200
		if !exists && getStatus != 404 {
			return nil, nil, errors.New(fmt.Sprintf("Could not read public dashboard for %s (%d): %s", m.uid, getStatus, string(getBody)))
		}
		var current struct {
			Uid         string `json:"uid"`
			AccessToken string `json:"accessToken"`
			IsEnabled   bool   `json:"isEnabled"`
		}
		if exists {
			if err := json.Unmarshal(getBody, &current); err != nil {
				return nil, nil, err
			}
		}

		switch {
		case m.public && !exists:
			// publish
			postStatus, postBody, err := do("POST", publicPath, map[string]any{
				"isEnabled":            true,
				"share":                "public",
				"timeSelectionEnabled": true,
			})
			if err != nil {
				return nil, nil, err
			}
			if 400 <= postStatus {
				return nil, nil, errors.New(fmt.Sprintf("Could not publish %s (%d): %s", m.uid, postStatus, string(postBody)))
			}
			if err := json.Unmarshal(postBody, &current); err != nil {
				return nil, nil, err
			}
			public = append(public, PublicDashboard{Title: m.title, Uid: m.uid, AccessToken: current.AccessToken, Unlisted: m.unlisted})
		case m.public && exists:
			// ensure enabled
			if !current.IsEnabled {
				patchPath := fmt.Sprintf("/api/dashboards/uid/%s/public-dashboards/%s", m.uid, current.Uid)
				patchStatus, patchBody, err := do("PATCH", patchPath, map[string]any{
					"isEnabled":            true,
					"share":                "public",
					"timeSelectionEnabled": true,
				})
				if err != nil {
					return nil, nil, err
				}
				if 400 <= patchStatus {
					return nil, nil, errors.New(fmt.Sprintf("Could not enable public %s (%d): %s", m.uid, patchStatus, string(patchBody)))
				}
			}
			public = append(public, PublicDashboard{Title: m.title, Uid: m.uid, AccessToken: current.AccessToken, Unlisted: m.unlisted})
		}
	}

	return titles, public, nil
}

// hasTag reports whether the dashboard json has the given tag
func hasTag(dashboard map[string]any, tag string) bool {
	tags, _ := dashboard["tags"].([]any)
	for _, t := range tags {
		if s, ok := t.(string); ok && s == tag {
			return true
		}
	}
	return false
}
