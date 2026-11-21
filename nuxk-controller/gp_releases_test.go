package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestGPReleaseCatalogChannels(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[
			{"id":10,"tag_name":"v0.5.0-alpha.5","prerelease":false,"body":"<!-- gp-release-stage: stable -->"},
			{"id":11,"tag_name":"v0.5.1-alpha.2","prerelease":true,"body":"<!-- gp-release-stage: alpha -->"},
			{"id":12,"tag_name":"v0.5.0","prerelease":true},
			{"id":13,"tag_name":"v0.5.1","prerelease":true,"body":"<!-- gp-release-stage: prerelease -->"},
			{"id":14,"tag_name":"v0.5.2-alpha.3","prerelease":true},
			{"id":15,"tag_name":"v0.4.4","prerelease":false},
			{"tag_name":"v0.8.0","prerelease":true,"body":"<!-- gp-release-stage: stable -->"},
			{"tag_name":"v0.8.1","prerelease":false,"body":"<!-- gp-release-stage: alpha -->"},
			{"tag_name":"v0.8.2","prerelease":true,"body":"<!-- gp-release-stage: alpha --><!-- gp-release-stage: alpha -->"},
			{"tag_name":"v0.8.3","prerelease":true,"body":"<!-- gp-release-stage: beta -->"},
			{"tag_name":"v0.8.4","prerelease":true,"body":"<!-- gp-release-stage: -->"},
			{"tag_name":"v0.8.5","prerelease":true,"body":"<!-- gp-release-stage: alpha -->\n<!-- gp-release-stage: -->"},
			{"tag_name":"v0.8.6"},
			{"tag_name":"v0.8.7","prerelease":false,"draft":true},
			{"tag_name":"vfinal","prerelease":false}
		]`)
	}))
	t.Cleanup(upstream.Close)
	previous := githubAPI
	t.Cleanup(func() { githubAPI = previous })
	githubAPI = upstream.URL
	host := NewPluginHost("")
	plugin := PluginInfo{Name: "gp", Releases: "github:o/r"}

	t.Run("GP records expose product versions and valid channels", func(t *testing.T) {
		list, err := host.Releases(t.Context(), plugin)
		if err != nil {
			t.Fatal(err)
		}
		var records []struct {
			Tag, Version, Channel string
			ID                    int `json:"release_id"`
		}
		b, err := json.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &records); err != nil {
			t.Fatal(err)
		}
		want := []struct {
			Tag, Version, Channel string
			ID                    int `json:"release_id"`
		}{
			{"v0.5.0-alpha.5", "0.5.0", "stable", 10},
			{"v0.5.1-alpha.2", "0.5.1", "alpha", 11},
			{"v0.5.0", "0.5.0", "alpha", 12},
			{"v0.5.1", "0.5.1", "prerelease", 13},
			{"v0.5.2-alpha.3", "0.5.2", "prerelease", 14},
			{"v0.4.4", "0.4.4", "stable", 15},
		}
		if !reflect.DeepEqual(records, want) {
			t.Errorf("GP catalog\n got %+v\nwant %+v", records, want)
		}
	})

	t.Run("other plugins keep the generic contract for the same repository", func(t *testing.T) {
		other := plugin
		other.Name = "other"
		list, err := host.Releases(t.Context(), other)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(list[0])
		if err != nil {
			t.Fatal(err)
		}
		if got := string(b); got != `{"tag":"v0.5.0-alpha.5","prerelease":false}` {
			t.Errorf("generic record = %s", got)
		}
		if len(list) != 14 {
			t.Errorf("generic catalog has %d records, want 14", len(list))
		}
	})
}
