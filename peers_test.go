package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestShareWithPeople(t *testing.T) {
	e := newTestEnv(t)
	alice := e.newUser("alice")
	bob := e.newUser("bob")
	carol := e.newUser("carol")

	trip := alice.mkdir("Trip", "")
	day1 := alice.mkdir("Day 1", trip.ID)
	photo := alice.upload("beach.jpg", []byte("JPEG beach"), day1.ID)
	notes := alice.upload("notes.txt", []byte("private notes"), "")
	single := alice.upload("itinerary.pdf", []byte("%PDF itinerary"), "")

	// The people list doesn't include yourself.
	var people []map[string]string
	alice.get("/api/people").json(t, &people)
	if len(people) != 3 { // admin, bob, carol
		t.Fatalf("people = %v", people)
	}

	// Only the owner can share, only with real users.
	expectStatus(t, bob.do("POST", "/api/folders/"+trip.ID+"/people", map[string]any{"username": "bob"}), http.StatusNotFound)
	expectStatus(t, alice.do("POST", "/api/folders/"+trip.ID+"/people", map[string]any{"username": "nobody"}), http.StatusNotFound)
	expectStatus(t, alice.do("POST", "/api/folders/"+trip.ID+"/people", map[string]any{"username": "alice"}), http.StatusBadRequest)

	var peers []PeerShare
	r := alice.do("POST", "/api/folders/"+trip.ID+"/people", map[string]any{"username": "BOB"})
	expectStatus(t, r, http.StatusOK)
	r.json(t, &peers)
	if len(peers) != 1 || peers[0].Username != "bob" || peers[0].CanEdit {
		t.Fatalf("peers = %+v", peers)
	}
	expectStatus(t, alice.do("POST", "/api/files/"+single.ID+"/people", map[string]any{"username": "bob", "can_edit": true}), http.StatusOK)
	// Owner's listing shows who it's shared with.
	root := alice.browse("")
	for _, d := range root.Folders {
		if d.ID == trip.ID && strings.Join(d.People, ",") != "bob" {
			t.Fatalf("folder people = %v", d.People)
		}
	}

	// Bob sees both items.
	var mine []PeerShare
	bob.get("/api/shared-with-me").json(t, &mine)
	if len(mine) != 2 || mine[0].Owner != "alice" {
		t.Fatalf("shared with bob = %+v", mine)
	}
	for _, p := range mine {
		if p.File != nil && p.CanEdit {
			t.Fatal("files can't be editable")
		}
	}
	// Bob can browse into subfolders and download, but not outside the share.
	var br struct {
		Breadcrumbs []Folder `json:"breadcrumbs"`
		Folders     []Folder `json:"folders"`
		Files       []File   `json:"files"`
		CanEdit     bool     `json:"can_edit"`
		Owner       string   `json:"owner"`
	}
	bob.get("/api/shared/browse?folder=" + trip.ID).json(t, &br)
	if len(br.Folders) != 1 || br.Folders[0].ID != day1.ID || br.CanEdit || br.Owner != "alice" {
		t.Fatalf("browse = %+v", br)
	}
	bob.get("/api/shared/browse?folder=" + day1.ID).json(t, &br)
	if len(br.Breadcrumbs) != 2 || br.Breadcrumbs[0].ID != trip.ID || len(br.Files) != 1 {
		t.Fatalf("browse day1 = %+v", br)
	}
	if got := bob.get("/api/shared/files/" + photo.ID + "/download"); got.str() != "JPEG beach" {
		t.Fatalf("download = %d %q", got.StatusCode, got.str())
	}
	expectStatus(t, bob.get("/api/shared/files/"+single.ID+"/download"), http.StatusOK)
	expectStatus(t, bob.get("/api/shared/files/"+notes.ID+"/download"), http.StatusNotFound)
	expectStatus(t, bob.get("/api/files/"+photo.ID+"/download"), http.StatusNotFound) // owner API stays owner-only
	expectStatus(t, bob.get("/api/shared/folders/"+trip.ID+"/zip"), http.StatusOK)
	// Carol has nothing.
	expectStatus(t, carol.get("/api/shared/browse?folder="+trip.ID), http.StatusNotFound)
	expectStatus(t, carol.get("/api/shared/files/"+photo.ID+"/download"), http.StatusNotFound)

	// Read-only: no uploading.
	expectStatus(t, bob.do("POST", "/api/shared/uploads", map[string]any{"name": "x.txt", "size": 1, "folder_id": trip.ID}), http.StatusForbidden)
	// Sharing again updates the permission.
	alice.do("POST", "/api/folders/"+trip.ID+"/people", map[string]any{"username": "bob", "can_edit": true}).json(t, &peers)
	if len(peers) != 1 || !peers[0].CanEdit {
		t.Fatalf("after update: %+v", peers)
	}
	f := bob.uploadVia("/api/shared/uploads", "bobs-photo.jpg", []byte("bob's photo"), day1.ID, "")
	alice.get("/api/browse?folder=" + day1.ID)
	got := alice.get("/api/files/" + f.ID + "/download")
	if got.str() != "bob's photo" {
		t.Fatal("upload should belong to the folder's owner")
	}
	// Carol can't continue Bob's upload.
	r = bob.do("POST", "/api/shared/uploads", map[string]any{"name": "big.bin", "size": 10, "folder_id": trip.ID})
	expectStatus(t, r, http.StatusCreated)
	var up struct {
		ID string `json:"id"`
	}
	r.json(t, &up)
	alice.do("POST", "/api/folders/"+trip.ID+"/people", map[string]any{"username": "carol", "can_edit": true})
	res := carol.request("PATCH", "/api/shared/uploads/"+up.ID, strings.NewReader("0123456789"), map[string]string{"Upload-Offset": "0", "Content-Type": "application/offset+octet-stream"})
	expectStatus(t, res, http.StatusNotFound)

	// Trashing the folder hides it; restoring brings it back.
	expectStatus(t, alice.do("DELETE", "/api/folders/"+trip.ID, nil), http.StatusNoContent)
	expectStatus(t, bob.get("/api/shared/files/"+photo.ID+"/download"), http.StatusNotFound)
	bob.get("/api/shared-with-me").json(t, &mine)
	if len(mine) != 1 {
		t.Fatalf("trashed folder still listed: %+v", mine)
	}

	// Bob can leave a share; Carol can't remove Bob's.
	var bobFile PeerShare
	for _, p := range mine {
		bobFile = p
	}
	expectStatus(t, carol.do("DELETE", "/api/people-shares/"+bobFile.ID, nil), http.StatusNotFound)
	expectStatus(t, bob.do("DELETE", "/api/people-shares/"+bobFile.ID, nil), http.StatusNoContent)
	bob.get("/api/shared-with-me").json(t, &mine)
	if len(mine) != 0 {
		t.Fatalf("after leaving: %+v", mine)
	}
}
