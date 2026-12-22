package handlers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/services/entitlements"
	"github.com/openpost/backend/internal/services/mediastore"
	"github.com/stretchr/testify/require"
)

// Safari plays a video only when the media URL answers byte ranges, and every
// browser needs them to seek.
func TestMediaAnswersByteRangesForVideoPlayback(t *testing.T) {
	t.Parallel()
	storage := mediastore.NewLocalStorage(t.TempDir(), "/media")
	srv := newMediaDirectUploadTestServer(t, storage, entitlements.NewSelfHostedService())
	key, err := storage.Save(t.Context(), "clip.mp4", strings.NewReader("0123456789"))
	require.NoError(t, err)
	_, err = srv.db.NewInsert().Model(&models.MediaAttachment{ID: "clip", WorkspaceID: "ws-1", FilePath: key, MimeType: "video/mp4", Size: 10, ProcessingStatus: "ready"}).Exec(t.Context())
	require.NoError(t, err)

	get := func(byteRange string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/media/clip", nil)
		req.Header.Set("Authorization", "Bearer web-token")
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		response := httptest.NewRecorder()
		srv.echo.ServeHTTP(response, req)
		return response
	}

	partial := get("bytes=2-5")
	require.Equal(t, http.StatusPartialContent, partial.Code, partial.Body.String())
	require.Equal(t, "bytes 2-5/10", partial.Header().Get("Content-Range"))
	require.Equal(t, "2345", partial.Body.String())
	require.Equal(t, "video/mp4", partial.Header().Get("Content-Type"))

	full := get("")
	require.Equal(t, http.StatusOK, full.Code)
	require.Equal(t, "bytes", full.Header().Get("Accept-Ranges"))
	require.Equal(t, "10", full.Header().Get("Content-Length"))
	require.Equal(t, "0123456789", full.Body.String())

	require.Equal(t, http.StatusRequestedRangeNotSatisfiable, get("bytes=20-30").Code)
}

type unreachableMediaStore struct{ *mediastore.LocalStorage }

func (unreachableMediaStore) OpenSeeker(context.Context, string) (io.ReadSeekCloser, error) {
	return nil, errors.New("object store unreachable")
}

// A missing file is a permanent 404; a failing store is not, so clients retry.
func TestMediaTellsAMissingFileFromAFailingStore(t *testing.T) {
	t.Parallel()
	get := func(storage mediastore.BlobStorage) *httptest.ResponseRecorder {
		srv := newMediaDirectUploadTestServer(t, storage, entitlements.NewSelfHostedService())
		_, err := srv.db.NewInsert().Model(&models.MediaAttachment{ID: "clip", WorkspaceID: "ws-1", FilePath: "clip.mp4", MimeType: "video/mp4", Size: 10, ProcessingStatus: "ready"}).Exec(t.Context())
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/media/clip", nil)
		req.Header.Set("Authorization", "Bearer web-token")
		response := httptest.NewRecorder()
		srv.echo.ServeHTTP(response, req)
		return response
	}
	local := mediastore.NewLocalStorage(t.TempDir(), "/media")
	missing := get(local)
	require.Equal(t, http.StatusNotFound, missing.Code)
	require.Contains(t, missing.Header().Get("Content-Type"), "application/json")
	failing := get(unreachableMediaStore{local})
	require.Equal(t, http.StatusInternalServerError, failing.Code)
	require.Contains(t, failing.Header().Get("Content-Type"), "application/json")
}

// presigningMediaStore stands in for S3: it keeps local bytes for streamed
// reads and records each presigned read it issues.
type presigningMediaStore struct {
	*mediastore.LocalStorage
	reads []mediastore.PresignedReadInput
}

func (s *presigningMediaStore) PresignRead(_ context.Context, input mediastore.PresignedReadInput) (string, error) {
	s.reads = append(s.reads, input)
	return "https://account.r2.cloudflarestorage.com/openpost/" + input.Key + "?X-Amz-Signature=signed", nil
}

func newMediaReadTestServer(t *testing.T, storage mediastore.BlobStorage) *mediaDirectUploadTestServer {
	t.Helper()
	srv := newMediaDirectUploadTestServer(t, storage, entitlements.NewSelfHostedService())
	for _, media := range []models.MediaAttachment{
		{ID: "clip", WorkspaceID: "ws-1", FilePath: "clip.mp4", MimeType: "video/mp4", Size: 10, FileHash: "clip-hash", ProcessingStatus: "ready"},
		{ID: "page", WorkspaceID: "ws-1", FilePath: "page.html", MimeType: "text/html", OriginalFilename: "page.html", Size: 10, FileHash: "page-hash", ProcessingStatus: "ready"},
	} {
		_, err := srv.db.NewInsert().Model(&media).Exec(t.Context())
		require.NoError(t, err)
	}
	return srv
}

type mediaRead struct {
	method, path, mode, dest, cookie, bearer, byteRange string
}

func (r mediaRead) serve(t *testing.T, srv *mediaDirectUploadTestServer) *httptest.ResponseRecorder {
	t.Helper()
	method := r.method
	if method == "" {
		method = http.MethodGet
	}
	path := r.path
	if path == "" {
		path = "/media/clip.mp4"
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	if r.mode != "" {
		req.Header.Set("Sec-Fetch-Mode", r.mode)
	}
	if r.dest != "" {
		req.Header.Set("Sec-Fetch-Dest", r.dest)
	}
	if r.cookie != "" {
		req.AddCookie(&http.Cookie{Name: "openpost_session", Value: r.cookie})
	}
	if r.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+r.bearer)
	}
	if r.byteRange != "" {
		req.Header.Set("Range", r.byteRange)
	}
	response := httptest.NewRecorder()
	srv.echo.ServeHTTP(response, req)
	return response
}

// Hosted browsers play originals from the object store, so video does not
// stream through the app server or its proxy.
func TestBrowserMediaPlaybackRedirectsToAPresignedStoreURL(t *testing.T) {
	t.Parallel()
	local := mediastore.NewLocalStorage(t.TempDir(), "/media")
	for name, content := range map[string]string{"clip.mp4": "0123456789", "page.html": "<script>1</script>"} {
		_, err := local.Save(t.Context(), name, strings.NewReader(content))
		require.NoError(t, err)
	}
	store := &presigningMediaStore{LocalStorage: local}
	srv := newMediaReadTestServer(t, store)

	for name, read := range map[string]mediaRead{
		"video element":   {mode: "no-cors", dest: "video", cookie: "web-token", byteRange: "bytes=0-"},
		"audio element":   {mode: "no-cors", dest: "audio", cookie: "web-token"},
		"open in new tab": {mode: "navigate", dest: "document", cookie: "web-token"},
	} {
		response := read.serve(t, srv)
		require.Equal(t, http.StatusFound, response.Code, name)
		require.Equal(t, "https://account.r2.cloudflarestorage.com/openpost/clip.mp4?X-Amz-Signature=signed", response.Header().Get("Location"), name)
		require.Equal(t, "private, no-store", response.Header().Get("Cache-Control"), name)
		require.Equal(t, "no-referrer", response.Header().Get("Referrer-Policy"), name)
		require.Contains(t, response.Header().Get("Vary"), "Sec-Fetch-Dest", name)
		require.Empty(t, response.Body.String(), name)
	}
	require.Len(t, store.reads, 3)
	require.Equal(t, mediastore.PresignedReadInput{Key: "clip.mp4", ContentType: "video/mp4"}, store.reads[0])

	unauthorized := mediaRead{mode: "no-cors", dest: "video"}.serve(t, srv)
	require.Equal(t, http.StatusUnauthorized, unauthorized.Code)
	require.Empty(t, unauthorized.Header().Get("Location"))
	wrongSession := mediaRead{mode: "navigate", dest: "document", cookie: "stolen"}.serve(t, srv)
	require.Equal(t, http.StatusUnauthorized, wrongSession.Code)
	require.Len(t, store.reads, 3, "no URL is signed before authorization succeeds")

	for name, read := range map[string]mediaRead{
		// Native apps and the CLI send a bearer header, which S3 rejects alongside a presigned query.
		"mobile bearer": {bearer: "web-token", byteRange: "bytes=2-5"},
		// Editors fetch media for decoding; following a redirect would need bucket CORS.
		"editor fetch":        {mode: "cors", dest: "empty", cookie: "web-token", byteRange: "bytes=2-5"},
		"canvas image source": {mode: "no-cors", dest: "image", cookie: "web-token", byteRange: "bytes=2-5"},
		"head":                {method: http.MethodHead, mode: "navigate", dest: "document", cookie: "web-token", byteRange: "bytes=2-5"},
	} {
		response := read.serve(t, srv)
		require.Equal(t, http.StatusPartialContent, response.Code, name)
		require.Empty(t, response.Header().Get("Location"), name)
		require.Equal(t, "video/mp4", response.Header().Get("Content-Type"), name)
		require.Equal(t, "bytes 2-5/10", response.Header().Get("Content-Range"), name)
		if read.method != http.MethodHead {
			require.Equal(t, "2345", response.Body.String(), name)
		}
	}

	// Active documents keep their forced download from the app server.
	page := mediaRead{path: "/media/page", mode: "navigate", dest: "document", cookie: "web-token"}.serve(t, srv)
	require.Equal(t, http.StatusOK, page.Code)
	require.Empty(t, page.Header().Get("Location"))
	require.Contains(t, page.Header().Get("Content-Disposition"), "attachment")
	require.Len(t, store.reads, 3)
}

// Self-hosted local storage has nothing to redirect to and keeps streaming.
func TestLocalStorageStreamsBrowserMediaPlayback(t *testing.T) {
	t.Parallel()
	local := mediastore.NewLocalStorage(t.TempDir(), "/media")
	_, err := local.Save(t.Context(), "clip.mp4", strings.NewReader("0123456789"))
	require.NoError(t, err)
	srv := newMediaReadTestServer(t, local)

	response := mediaRead{mode: "no-cors", dest: "video", cookie: "web-token"}.serve(t, srv)
	require.Equal(t, http.StatusOK, response.Code)
	require.Empty(t, response.Header().Get("Location"))
	require.Equal(t, "0123456789", response.Body.String())
}

// Legacy local records store absolute /data/media/<filename> paths in file_path.
// Direct browser navigation must presign the same flat object key that streamed
// reads, thumbnails, avatars, and S3 uploads use.
func TestLegacyLocalMediaPathsRedirectToFlatS3ObjectKeys(t *testing.T) {
	t.Parallel()

	type legacyFixture struct {
		id         string
		fileName   string
		content    string
		thumbMDKey string
		thumbMD    string
		thumbSMKey string
		thumbSM    string
	}
	fixtures := []legacyFixture{
		{
			id:         "900f0b2f-c730-4ee3-b67e-85e0fc64b280",
			fileName:   "900f0b2f-c730-4ee3-b67e-85e0fc64b280.png",
			content:    "png-bytes-900f",
			thumbMDKey: "md_900f0b2f-c730-4ee3-b67e-85e0fc64b280.jpg",
			thumbMD:    "jpg-md-900f",
			thumbSMKey: "sm_900f0b2f-c730-4ee3-b67e-85e0fc64b280.jpg",
			thumbSM:    "jpg-sm-900f",
		},
		{
			id:         "2af84927-774c-474e-a9e9-91544444656e",
			fileName:   "2af84927-774c-474e-a9e9-91544444656e.png",
			content:    "png-bytes-2af8",
			thumbMDKey: "md_2af84927-774c-474e-a9e9-91544444656e.jpg",
			thumbMD:    "jpg-md-2af8",
			thumbSMKey: "sm_2af84927-774c-474e-a9e9-91544444656e.jpg",
			thumbSM:    "jpg-sm-2af8",
		},
	}

	avatars := map[string]string{
		"avatar_account_8e41153f-8fbf-43f0-a0fd-8abf9c897c5c_e6886c3d-1128-4b3a-be58-4fbab5ae7e44.jpg": "avatar-ig",
		"avatar_account_a90bc4a4-7c1b-406a-943d-c43d4ce1f124_34757666-b8bf-4545-914f-92d9ad08165d.jpg": "avatar-fb",
	}

	local := mediastore.NewLocalStorage(t.TempDir(), "/media")
	for _, f := range fixtures {
		_, err := local.Save(t.Context(), f.fileName, strings.NewReader(f.content))
		require.NoError(t, err)
		_, err = local.Save(t.Context(), f.thumbMDKey, strings.NewReader(f.thumbMD))
		require.NoError(t, err)
		_, err = local.Save(t.Context(), f.thumbSMKey, strings.NewReader(f.thumbSM))
		require.NoError(t, err)
	}
	for key, content := range avatars {
		_, err := local.Save(t.Context(), key, strings.NewReader(content))
		require.NoError(t, err)
	}

	store := &presigningMediaStore{LocalStorage: local}
	srv := newMediaDirectUploadTestServer(t, store, entitlements.NewSelfHostedService())
	profileHandler := NewProfileHandler(srv.db, nil, store)
	srv.echo.GET("/avatars/:id", profileHandler.serveAvatar)
	srv.echo.HEAD("/avatars/:id", profileHandler.serveAvatar)

	for _, f := range fixtures {
		_, err := srv.db.NewInsert().Model(&models.MediaAttachment{
			ID:               f.id,
			WorkspaceID:      "ws-1",
			FilePath:         "/data/media/" + f.fileName,
			StorageType:      "local",
			MimeType:         "image/png",
			Size:             int64(len(f.content)),
			FileHash:         "hash-" + f.id,
			ProcessingStatus: "ready",
			ThumbnailsJSON:   `{"md":"` + f.thumbMDKey + `","sm":"` + f.thumbSMKey + `"}`,
		}).Exec(t.Context())
		require.NoError(t, err)
	}
	// Missing object backing a DB record should answer 404 when streamed.
	_, err := srv.db.NewInsert().Model(&models.MediaAttachment{
		ID:               "5df338f7-6ab4-4850-a46a-3bc6766103a4",
		WorkspaceID:      "ws-1",
		FilePath:         "/data/media/5df338f7-6ab4-4850-a46a-3bc6766103a4.png",
		StorageType:      "local",
		MimeType:         "image/png",
		Size:             10,
		FileHash:         "hash-missing",
		ProcessingStatus: "failed",
	}).Exec(t.Context())
	require.NoError(t, err)

	for _, f := range fixtures {
		// Direct browser navigation redirects to the normalized flat R2 object key.
		nav := mediaRead{
			path:   "/media/" + f.id,
			mode:   "navigate",
			dest:   "document",
			cookie: "web-token",
		}.serve(t, srv)
		require.Equal(t, http.StatusFound, nav.Code, f.id)
		require.Equal(t, "https://account.r2.cloudflarestorage.com/openpost/"+f.fileName+"?X-Amz-Signature=signed", nav.Header().Get("Location"), f.id)
		require.NotContains(t, nav.Header().Get("Location"), "/data/media/", f.id)
		require.Equal(t, "private, no-store", nav.Header().Get("Cache-Control"), f.id)
		require.Equal(t, "no-referrer", nav.Header().Get("Referrer-Policy"), f.id)

		// Streamed bearer and CORS reads serve the flat object key without redirecting.
		for name, read := range map[string]mediaRead{
			"bearer": {path: "/media/" + f.id, bearer: "web-token"},
			"cors":   {path: "/media/" + f.id, mode: "cors", dest: "empty", cookie: "web-token"},
		} {
			resp := read.serve(t, srv)
			require.Equal(t, http.StatusOK, resp.Code, f.id+" "+name)
			require.Empty(t, resp.Header().Get("Location"), f.id+" "+name)
			require.Equal(t, "image/png", resp.Header().Get("Content-Type"), f.id+" "+name)
			require.Equal(t, f.content, resp.Body.String(), f.id+" "+name)
		}

		// Thumbnails serve flat keys without redirecting.
		for size, want := range map[string]string{"md": f.thumbMD, "sm": f.thumbSM} {
			resp := mediaRead{path: "/media/" + f.id + "/thumb/" + size, cookie: "web-token"}.serve(t, srv)
			require.Equal(t, http.StatusOK, resp.Code, f.id+" "+size)
			require.Empty(t, resp.Header().Get("Location"), f.id+" "+size)
			require.Equal(t, "image/jpeg", resp.Header().Get("Content-Type"), f.id+" "+size)
			require.Equal(t, want, resp.Body.String(), f.id+" "+size)
		}
	}

	require.Len(t, store.reads, len(fixtures))
	require.Equal(t, mediastore.PresignedReadInput{Key: "900f0b2f-c730-4ee3-b67e-85e0fc64b280.png", ContentType: "image/png"}, store.reads[0])
	require.Equal(t, mediastore.PresignedReadInput{Key: "2af84927-774c-474e-a9e9-91544444656e.png", ContentType: "image/png"}, store.reads[1])

	// Unauthorized direct navigation must not sign or redirect.
	unauth := mediaRead{path: "/media/900f0b2f-c730-4ee3-b67e-85e0fc64b280", mode: "navigate", dest: "document"}.serve(t, srv)
	require.Equal(t, http.StatusUnauthorized, unauth.Code)
	require.Empty(t, unauth.Header().Get("Location"))
	require.Len(t, store.reads, len(fixtures))

	// Avatars serve flat keys directly.
	for key, content := range avatars {
		resp := mediaRead{path: "/avatars/" + key}.serve(t, srv)
		require.Equal(t, http.StatusOK, resp.Code, key)
		require.Empty(t, resp.Header().Get("Location"), key)
		require.Equal(t, "image/jpeg", resp.Header().Get("Content-Type"), key)
		require.Equal(t, content, resp.Body.String(), key)
	}
	missingAvatar := mediaRead{path: "/avatars/avatar_account_missing.jpg"}.serve(t, srv)
	require.Equal(t, http.StatusNotFound, missingAvatar.Code)

	// Missing DB row and missing backing object both answer 404 JSON.
	missingRow := mediaRead{path: "/media/does-not-exist", bearer: "web-token"}.serve(t, srv)
	require.Equal(t, http.StatusNotFound, missingRow.Code)
	require.Contains(t, missingRow.Header().Get("Content-Type"), "application/json")

	missingObj := mediaRead{path: "/media/5df338f7-6ab4-4850-a46a-3bc6766103a4", bearer: "web-token"}.serve(t, srv)
	require.Equal(t, http.StatusNotFound, missingObj.Code)
	require.Contains(t, missingObj.Header().Get("Content-Type"), "application/json")
}

// Local storage direct browser navigation with legacy /data/media/<filename>
// paths keeps streaming from the flat local key with no redirect.
func TestLocalStorageLegacyMediaPathStreamsDirectNavigation(t *testing.T) {
	t.Parallel()
	local := mediastore.NewLocalStorage(t.TempDir(), "/media")
	const fileName = "900f0b2f-c730-4ee3-b67e-85e0fc64b280.png"
	_, err := local.Save(t.Context(), fileName, strings.NewReader("png-local-bytes"))
	require.NoError(t, err)

	srv := newMediaDirectUploadTestServer(t, local, entitlements.NewSelfHostedService())
	_, err = srv.db.NewInsert().Model(&models.MediaAttachment{
		ID:               "900f0b2f-c730-4ee3-b67e-85e0fc64b280",
		WorkspaceID:      "ws-1",
		FilePath:         "/data/media/" + fileName,
		StorageType:      "local",
		MimeType:         "image/png",
		Size:             15,
		FileHash:         "hash-local-900f",
		ProcessingStatus: "ready",
	}).Exec(t.Context())
	require.NoError(t, err)

	resp := mediaRead{
		path:   "/media/900f0b2f-c730-4ee3-b67e-85e0fc64b280",
		mode:   "navigate",
		dest:   "document",
		cookie: "web-token",
	}.serve(t, srv)
	require.Equal(t, http.StatusOK, resp.Code)
	require.Empty(t, resp.Header().Get("Location"))
	require.Equal(t, "image/png", resp.Header().Get("Content-Type"))
	require.Equal(t, "png-local-bytes", resp.Body.String())
}
