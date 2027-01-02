package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
)

func gitPreviewError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, datasource.ErrDataSourceNotFound):
		c.JSON(404, gin.H{"error": "git_preview_not_found"})
	case errors.Is(err, types.ErrGitAuthorizationFailed):
		c.JSON(http.StatusConflict, gin.H{"error": types.ErrGitAuthorizationFailed.Error()})
	case errors.Is(err, types.ErrGitRemovalRequired):
		c.JSON(409, gin.H{"error": "confirm_removal_required"})
	case errors.Is(err, types.ErrGitPreviewInvalid):
		c.JSON(409, gin.H{"error": "git_preview_invalid"})
	case errors.Is(err, datasource.ErrInvalidConfig):
		c.JSON(400, gin.H{"error": "invalid_git_request"})
	default:
		c.JSON(500, gin.H{"error": "git_preview_failed"})
	}
}

func gitBody(c *gin.Context, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 128<<10))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		gitPreviewError(c, datasource.ErrInvalidConfig)
		return false
	}
	return true
}

func gitPage(c *gin.Context) (int, int, bool) {
	page, e := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, f := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	if e != nil || f != nil || page < 1 || size < 1 || size > 100 {
		gitPreviewError(c, datasource.ErrInvalidConfig)
		return 0, 0, false
	}
	return page, size, true
}

func writeGitPreview(c *gin.Context, p *types.GitPreview, err error, page, size int) {
	if err != nil {
		gitPreviewError(c, err)
		return
	}
	view := *p
	view.Changes = p.Page(page, size)
	c.JSON(http.StatusOK, struct {
		types.GitPreview
		PageNumber int  `json:"page"`
		PageSize   int  `json:"page_size"`
		Total      int  `json:"total"`
		CanDisable bool `json:"can_disable"`
	}{view, page, size, len(p.Changes), p.CanDisable()})
}

func (h *DataSourceHandler) PreviewGit(c *gin.Context) {
	page, size, ok := gitPage(c)
	if !ok {
		return
	}
	var req struct {
		Include        []string `json:"include"`
		CreateSeparate []string `json:"create_separate"`
		Exclude        []string `json:"exclude"`
	}
	if !gitBody(c, &req) {
		return
	}
	p, err := h.service.PreviewGit(c.Request.Context(), c.Param("id"), req.Include, req.Exclude, req.CreateSeparate...)
	writeGitPreview(c, p, err, page, size)
}

func (h *DataSourceHandler) GetGitPreview(c *gin.Context) {
	page, size, ok := gitPage(c)
	if !ok {
		return
	}
	p, err := h.service.GetGitPreview(c.Request.Context(), c.Param("id"), c.Param("previewID"))
	writeGitPreview(c, p, err, page, size)
}

func (h *DataSourceHandler) GitHistory(c *gin.Context) {
	page, size, ok := gitPage(c)
	if !ok {
		return
	}
	view, err := h.service.GitHistory(c.Request.Context(), c.Param("id"), page, size)
	if err != nil {
		gitPreviewError(c, err)
		return
	}
	c.JSON(200, view)
}

func (h *DataSourceHandler) GetGitTask(c *gin.Context) {
	page, size, ok := gitPage(c)
	if !ok {
		return
	}
	v, err := h.service.GetGitTask(c.Request.Context(), c.Param("id"), c.Param("previewID"), page, size)
	if err != nil {
		gitPreviewError(c, err)
		return
	}
	c.JSON(200, v)
}
func (h *DataSourceHandler) RetryGit(c *gin.Context) {
	var req struct {
		Ordinal    *int `json:"ordinal"`
		Generation *int `json:"generation"`
	}
	if !gitBody(c, &req) {
		return
	}
	if req.Ordinal == nil || req.Generation == nil || *req.Ordinal < 0 || *req.Generation <= 0 {
		gitPreviewError(c, datasource.ErrInvalidConfig)
		return
	}
	task, err := h.service.RetryGit(c.Request.Context(), c.Param("id"), c.Param("previewID"), *req.Ordinal, *req.Generation)
	if err != nil {
		gitPreviewError(c, err)
		return
	}
	c.JSON(http.StatusOK, task)
}

func (h *DataSourceHandler) DisableGit(c *gin.Context) {
	d := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 128<<10))
	token := func(want any) bool { v, err := d.Token(); return err == nil && v == want }
	var paths []string
	if !token(json.Delim('{')) {
		gitPreviewError(c, datasource.ErrInvalidConfig)
		return
	}
	field, err := d.Token()
	if err != nil || !(field == "paths" && d.Decode(&paths) == nil || field == "all_guarded" && token(true)) || !token(json.Delim('}')) || d.Decode(new(any)) != io.EOF {
		gitPreviewError(c, datasource.ErrInvalidConfig)
		return
	}
	if field == "all_guarded" {
		p, err := h.service.GetGitPreview(c.Request.Context(), c.Param("id"), c.Param("previewID"))
		if err != nil {
			gitPreviewError(c, err)
			return
		}
		if !p.Guarded || !p.CanDisable() {
			gitPreviewError(c, types.ErrGitPreviewInvalid)
			return
		}
		for _, change := range p.Changes {
			if change.Kind == types.GitPendingDisable {
				paths = append(paths, change.Path)
			}
		}
	}
	task, err := h.service.DisableGit(c.Request.Context(), c.Param("id"), c.Param("previewID"), paths)
	if err != nil {
		gitPreviewError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, task)
}

func (h *DataSourceHandler) ConfirmGit(c *gin.Context) {
	var req *struct {
		ConfirmPublish bool `json:"confirm_publish"`
		ConfirmRemoval bool `json:"confirm_removal"`
	}
	if !gitBody(c, &req) {
		return
	}
	if req == nil {
		gitPreviewError(c, datasource.ErrInvalidConfig)
		return
	}
	confirm := h.service.ConfirmGit
	if req.ConfirmPublish {
		confirm = h.service.PublishGit
	}
	task, err := confirm(c.Request.Context(), c.Param("id"), c.Param("previewID"), req.ConfirmRemoval)
	if err != nil {
		gitPreviewError(c, err)
		return
	}
	c.JSON(http.StatusOK, task)
}

func gitEmptyBody(c *gin.Context) bool {
	var req *struct{}
	if !gitBody(c, &req) {
		return false
	}
	if req == nil {
		gitPreviewError(c, datasource.ErrInvalidConfig)
		return false
	}
	return true
}

func (h *DataSourceHandler) ReconcileGit(c *gin.Context) {
	if !gitEmptyBody(c) {
		return
	}
	p, task, err := h.service.ReconcileGit(c.Request.Context(), c.Param("id"))
	if err != nil {
		gitPreviewError(c, err)
		return
	}
	if task != nil {
		c.JSON(http.StatusAccepted, task)
		return
	}
	writeGitPreview(c, p, nil, 1, 50)
}

func (h *DataSourceHandler) SyncGitNow(c *gin.Context) {
	if !gitEmptyBody(c) {
		return
	}
	task, err := h.service.SyncGitNow(c.Request.Context(), c.Param("id"))
	if err != nil {
		gitPreviewError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, task)
}

func (h *DataSourceHandler) PreviewGitSettings(c *gin.Context) {
	var req types.GitSyncSettings
	if !gitBody(c, &req) {
		return
	}
	p, err := h.service.PreviewGitSettings(c.Request.Context(), c.Param("id"), req)
	writeGitPreview(c, p, err, 1, 50)
}

func (h *DataSourceHandler) ConfigureGitSync(c *gin.Context) {
	var req types.GitSyncSettings
	if !gitBody(c, &req) {
		return
	}
	policy, err := h.service.ConfigureGitSync(c.Request.Context(), c.Param("id"), req)
	if errors.Is(err, types.ErrGitReconcileAfterSave) {
		c.JSON(http.StatusOK, gin.H{"reconcile_failed": true, "policy": policy})
		return
	}
	if err != nil {
		gitPreviewError(c, err)
		return
	}
	c.JSON(http.StatusOK, policy)
}
