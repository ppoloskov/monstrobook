package realtime

import (
	"encoding/json"
	"strings"
	"testing"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/events"
	"monstrobook/internal/item"
)

func testPrincipal(userType string, explicit, allLibs, allTags bool, libs, tags []string) *auth.Principal {
	return auth.NewPrincipal(db.User{
		ID:       userType + "-1",
		Type:     db.Ptr(userType),
		IsActive: true,
		Permissions: db.JSON[db.Permissions]{V: db.Permissions{
			AccessAllLibraries:    allLibs,
			AccessAllTags:         allTags,
			AccessExplicitContent: explicit,
			LibrariesAccessible:   libs,
			ItemTagsSelected:      tags,
		}},
	})
}

func TestFilterItemsNoCopyWhenAllVisible(t *testing.T) {
	u := auth.NewPrincipal(db.User{
		ID:       "u1",
		Type:     db.Ptr("root"),
		IsActive: true,
		Permissions: db.JSON[db.Permissions]{V: db.Permissions{
			AccessAllLibraries:    true,
			AccessAllTags:         true,
			AccessExplicitContent: true,
		}},
	})
	views := []item.Minified{{ID: "i1", LibraryID: "l1"}, {ID: "i2", LibraryID: "l1"}}
	got, ok := filterItems(u, views)
	if !ok {
		t.Fatal("expected ok=true")
	}
	out := got.([]item.Minified)
	if len(out) != 2 || &out[0] != &views[0] {
		t.Fatalf("expected original slice without copy when all items pass")
	}

	restricted := auth.NewPrincipal(db.User{
		ID:       "u2",
		Type:     db.Ptr("user"),
		IsActive: true,
		Permissions: db.JSON[db.Permissions]{V: db.Permissions{
			LibrariesAccessible:   []string{"l1"},
			AccessAllTags:         true,
			AccessExplicitContent: true,
		}},
	})
	mixed := []item.Minified{{ID: "i1", LibraryID: "l1"}, {ID: "i2", LibraryID: "l2"}}
	got2, ok2 := filterItems(restricted, mixed)
	if !ok2 {
		t.Fatal("expected ok=true")
	}
	out2 := got2.([]item.Minified)
	if len(out2) != 1 || out2[0].ID != "i1" {
		t.Fatalf("filtered = %+v, want [i1]", out2)
	}
}

func TestPayloadForUserTaskFiltering(t *testing.T) {
	admin := testPrincipal("admin", true, true, true, nil, nil)
	root := testPrincipal("root", true, true, true, nil, nil)
	lib1Mystery := testPrincipal("user", false, false, false, []string{"lib-1"}, []string{"mystery"})
	lib1Explicit := testPrincipal("user", true, false, false, []string{"lib-1"}, []string{"mystery"})
	lib2Mystery := testPrincipal("user", false, false, false, []string{"lib-2"}, []string{"mystery"})
	lib1AllTags := testPrincipal("user", false, false, true, []string{"lib-1"}, nil)

	embedTask := events.NewTask("t1", "embed-metadata", map[string]string{"libraryItemId": "i1"}).ForAdmin()
	encodeTask := events.NewTask("t2", "encode-m4b", map[string]string{"libraryItemId": "i1"}).ForAdmin()
	// Even without .ForAdmin(), embed-metadata and encode-m4b are admin-only by action.
	embedUnscoped := events.NewTask("t3", "embed-metadata", map[string]string{"libraryId": "lib-1"}).ForLibrary("lib-1")
	opmlTask := events.NewTask("t4", "opml-import", struct{}{}).ForAdmin()
	noLibTask := events.NewTask("t5", "custom-task", struct{}{})
	scanTask := events.NewTask("t6", "library-scan", map[string]string{"libraryId": "lib-1"}).ForLibrary("lib-1")
	dlClean := events.NewTask("t7", "download-podcast-episode", map[string]string{"libraryId": "lib-1"}).ForItem("lib-1", false, []string{"mystery"})
	dlExplicit := events.NewTask("t8", "download-podcast-episode", map[string]string{"libraryId": "lib-1"}).ForItem("lib-1", true, []string{"mystery"})
	dlOtherTag := events.NewTask("t9", "download-podcast-episode", map[string]string{"libraryId": "lib-1"}).ForItem("lib-1", false, []string{"horror"})

	// Scope must never serialize in JSON.
	raw, err := json.Marshal(dlExplicit)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "Scope") || strings.Contains(string(raw), "AdminOnly") || strings.Contains(string(raw), "mystery") {
		t.Fatalf("Task Scope leaked into JSON: %s", raw)
	}

	cases := []struct {
		name string
		user *auth.Principal
		task events.Task
		want bool
	}{
		{"admin sees embed", admin, embedTask, true},
		{"root sees encode", root, encodeTask, true},
		{"admin sees opml", admin, opmlTask, true},
		{"admin sees no-lib", admin, noLibTask, true},
		{"user denied embed", lib1AllTags, embedTask, false},
		{"user denied encode", lib1AllTags, encodeTask, false},
		{"user denied embed by action even with library", lib1AllTags, embedUnscoped, false},
		{"user denied opml", lib1AllTags, opmlTask, false},
		{"user denied task without library", lib1AllTags, noLibTask, false},
		{"lib1 user sees lib1 scan", lib1Mystery, scanTask, true},
		{"lib2 user denied lib1 scan", lib2Mystery, scanTask, false},
		{"lib1 mystery user sees clean mystery download", lib1Mystery, dlClean, true},
		{"lib2 user denied lib1 download", lib2Mystery, dlClean, false},
		{"non-explicit user denied explicit download", lib1Mystery, dlExplicit, false},
		{"explicit user sees explicit download", lib1Explicit, dlExplicit, true},
		{"tag-restricted user denied other-tag download", lib1Mystery, dlOtherTag, false},
		{"all-tags user sees other-tag download", lib1AllTags, dlOtherTag, true},
	}
	for _, tc := range cases {
		if _, got := payloadForUser(tc.user, tc.task); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPayloadForUserEpisodeDownloadAndScopedEvent(t *testing.T) {
	admin := testPrincipal("admin", true, true, true, nil, nil)
	lib1Mystery := testPrincipal("user", false, false, false, []string{"lib-1"}, []string{"mystery"})
	lib1Explicit := testPrincipal("user", true, false, false, []string{"lib-1"}, []string{"mystery"})
	lib2Mystery := testPrincipal("user", false, false, false, []string{"lib-2"}, []string{"mystery"})
	lib1AllTags := testPrincipal("user", false, false, true, []string{"lib-1"}, nil)

	lib1 := "lib-1"
	dl := item.EpisodeDownload{
		ID:              "dl-1",
		LibraryItemID:   "item-1",
		LibraryID:       &lib1,
		PodcastExplicit: true,
	}.WithTags([]string{"mystery"})

	raw, err := json.Marshal(dl)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mystery") || strings.Contains(string(raw), `"tags"`) {
		t.Fatalf("EpisodeDownload unexported tags leaked into JSON: %s", raw)
	}

	if _, ok := payloadForUser(admin, dl); !ok {
		t.Error("admin should see explicit tagged EpisodeDownload")
	}
	if _, ok := payloadForUser(lib1Explicit, dl); !ok {
		t.Error("explicit user with matching library and tag should see EpisodeDownload")
	}
	if _, ok := payloadForUser(lib1Mystery, dl); ok {
		t.Error("non-explicit user must not see explicit EpisodeDownload")
	}
	if _, ok := payloadForUser(lib2Mystery, dl); ok {
		t.Error("other-library user must not see EpisodeDownload")
	}
	dlWrongTag := item.EpisodeDownload{
		ID:            "dl-2",
		LibraryItemID: "item-2",
		LibraryID:     &lib1,
	}.WithTags([]string{"other"})
	if _, ok := payloadForUser(lib1Mystery, dlWrongTag); ok {
		t.Error("tag-restricted user must not see EpisodeDownload with non-selected tag")
	}
	if _, ok := payloadForUser(lib1AllTags, dlWrongTag); !ok {
		t.Error("all-tags user in library should see non-explicit EpisodeDownload")
	}

	scoped := item.ScopeEvent(item.Access{LibraryID: "lib-1", Explicit: true, Tags: []string{"mystery"}}, "item-1")
	if got, ok := payloadForUser(lib1Explicit, scoped); !ok || got != "item-1" {
		t.Errorf("lib1Explicit scoped = (%#v, %v), want (\"item-1\", true)", got, ok)
	}
	if _, ok := payloadForUser(lib1Mystery, scoped); ok {
		t.Error("non-explicit user must not receive ScopedEvent")
	}
	if _, ok := payloadForUser(lib2Mystery, scoped); ok {
		t.Error("other-library user must not receive ScopedEvent")
	}
	if got, ok := payloadForUser(admin, scoped); !ok || got != "item-1" {
		t.Errorf("admin scoped = (%#v, %v), want (\"item-1\", true)", got, ok)
	}
}
