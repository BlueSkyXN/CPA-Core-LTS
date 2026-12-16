package management

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"gopkg.in/yaml.v3"
)

// ConfigV8ContextKey marks operations registered by the v8 API that save configuration.
const ConfigV8ContextKey = "management.config-v8"

// ConfigV8 serves the persisted configuration using v8 names. GET is a view;
// only a successful configuration mutation migrates the stored document.
// GET /config.yaml?raw=true returns the exact stored file bytes without v8
// layout projection or re-encoding.
//
// Reads return an ETag holding the SHA-256 of the on-disk config bytes.
// Writes require the exact ETag of the edited snapshot in If-Match.
// Missing revisions return 428; stale or ambiguous revisions return 412.
func (h *Handler) ConfigV8(c *gin.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	onDisk, err := config.ReadConfigFileSnapshot(h.configFilePath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "read_failed"})
		return
	}
	raw := onDisk.Bytes()
	c.Header("ETag", configRevision(raw))
	if c.Request.Method == http.MethodGet {
		c.Header("X-CPA-Codex-Compaction", "1")
	}
	if c.Request.Method != http.MethodGet && !checkConfigRevision(c, raw, true) {
		return
	}
	yamlRequest := strings.HasSuffix(c.FullPath(), "/config.yaml")
	if c.Request.Method == http.MethodGet && yamlRequest {
		c.Header("X-CPA-Codex-Video", "1")
		c.Header("X-CPA-Config-Raw", "1")
	}
	if c.Request.Method == http.MethodGet && yamlRequest && configV8RawYAMLRequested(c) {
		c.Header("Cache-Control", "no-store")
		c.Header("X-Content-Type-Options", "nosniff")
		useConfigServerID(c, rawConfigServerID(raw, managementRequestIdentity(c).id))
		c.Data(http.StatusOK, configYAMLContentType(raw), raw)
		return
	}
	data, commentedSections, err := config.ProjectV8ConfigLayout(onDisk.Bytes())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid_config", "message": err.Error()})
		return
	}
	doc, err := config.DecodeFirstConfigDocument(data)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid_config"})
		return
	}
	root := doc.Content[0]
	path := strings.Trim(c.Param("path"), "/")
	parts := []string{}
	if path != "" {
		parts = strings.Split(path, "/")
	}
	if c.Request.Method == http.MethodGet {
		id, errID := config.ProjectConfigServerID(root, managementRequestIdentity(c).id)
		if errID != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid_config", "message": errID.Error()})
			return
		}
		config.ProjectV8ConfigAliases(root, strings.Join(parts, "."))
		if !yamlRequest {
			if servers := configV8Node(root, v8ICEServersPath); servers != nil && servers.Kind == yaml.SequenceNode {
				for _, server := range servers.Content {
					deleteConfigV8Path(server, []string{"username"})
					deleteConfigV8Path(server, []string{"credential"})
				}
			}
			h.injectV8APIKeyAuthIndexesLocked(root, data)
		}
		value := configV8Node(root, parts)
		if value == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("ETag", configRevision(raw))
		if yamlRequest {
			data, err = config.ReplaceFirstConfigDocument(data, doc)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid_config", "message": err.Error()})
				return
			}
			useConfigServerID(c, id)
			c.Data(http.StatusOK, configYAMLContentType(data), data)
			return
		}
		if !configV8StringMapKeys(value) {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "config_not_json_compatible", "message": "Use the YAML configuration endpoint for this document."})
			return
		}
		var result any
		if err = value.Decode(&result); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "decode_failed"})
			return
		}
		encoded, errJSON := json.Marshal(result)
		if errJSON != nil {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "config_not_json_compatible", "message": "Use the YAML configuration endpoint for this document."})
			return
		}
		useConfigServerID(c, id)
		c.Data(http.StatusOK, "application/json; charset=utf-8", encoded)
		return
	}
	if errProject := onDisk.ProjectEphemeralServerID(root); errProject != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": errProject.Error()})
		return
	}
	var rootUpdate []byte
	before := cloneConfigV8Node(root)
	config.ProjectV8ConfigAliases(root, strings.Join(parts, "."))
	if c.Request.Method == http.MethodDelete {
		if len(parts) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cannot_delete_config"})
			return
		}
		if !deleteConfigV8Path(root, parts) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
	} else {
		body, errRead := io.ReadAll(c.Request.Body)
		if errRead != nil {
			c.JSON(clienterror.HTTPStatusFromErrorOr(errRead, http.StatusBadRequest), gin.H{"error": "invalid_body"})
			return
		}
		if !yamlRequest && !json.Valid(body) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
			return
		}
		update, errBody := config.DecodeFirstConfigDocument(body)
		if errBody != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body", "message": errBody.Error()})
			return
		}
		if yamlRequest {
			// YAML PUT replaces the stream. JSON and path operations can only
			// edit the first document and keep the current suffix.
			data = body
		}
		stripAPIKeysAuthIndexesFromUpdate(parts, update)
		if len(parts) == 0 && update.Content[0].Kind != yaml.MappingNode {
			c.JSON(http.StatusBadRequest, gin.H{"error": "config_must_be_object"})
			return
		}
		if len(parts) == 0 {
			rootUpdate = body
			if err = config.NormalizeV8ConfigAliases(update.Content[0]); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": err.Error()})
				return
			}
		}
		// Paths identify YAML keys, never array indexes. Lists are replaced whole.
		dst := root
		for _, part := range parts {
			if part == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_path"})
				return
			}
			promoteNullYAMLMappingNode(dst)
			if dst.Kind != yaml.MappingNode {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_path"})
				return
			}
			next := configV8Node(dst, []string{part})
			if next == nil {
				next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
				dst.Content = append(dst.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: part}, next)
			}
			dst = next
		}
		if c.Request.Method == http.MethodPatch {
			mergeConfigV8Patch(dst, update.Content[0])
		} else {
			if len(parts) == 0 {
				doc.HeadComment = update.HeadComment
				doc.FootComment = update.FootComment
			}
			if dst.Kind == yaml.ScalarNode && update.Content[0].Kind == yaml.ScalarNode {
				update.Content[0].HeadComment = dst.HeadComment
				update.Content[0].LineComment = dst.LineComment
				update.Content[0].FootComment = dst.FootComment
			}
			*dst = *update.Content[0]
		}
	}
	if err = config.NormalizeV8ConfigAliases(root); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": err.Error()})
		return
	}
	if !yamlRequest && c.Request.Method != http.MethodDelete {
		if errTURN := preserveV8TURNSecrets(root, before); errTURN != nil {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "ambiguous_turn_credentials", "message": errTURN.Error()})
			return
		}
	}
	// Revisions are owned by Home and must not become ordinary editable settings.
	for _, field := range []string{"credentials/concurrency/lifecycle-config-revision", "credentials/concurrency/observation-barrier-revision", "plugins/auth-revision"} {
		old := configV8Node(before, strings.Split(field, "/"))
		next := configV8Node(root, strings.Split(field, "/"))
		var a, b any
		if old != nil {
			_ = old.Decode(&a)
		}
		if next != nil {
			_ = next.Decode(&b)
		}
		if !reflect.DeepEqual(a, b) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "read_only_field", "field": field})
			return
		}
	}
	stripAPIKeysAuthIndexesFromRoot(root)
	id, errID := config.EnsureManagementServerID(root)
	if errID != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_config", "message": errID.Error()})
		return
	}
	config.NormalizeCollectionNodeStyles(root)
	data, err = config.ReplaceFirstConfigDocument(data, doc)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": err.Error()})
		return
	}
	next, err := config.ParseConfigBytes(data)
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_config", "message": err.Error()})
		return
	}
	if err = config.ValidateV8Config(data); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": err.Error()})
		return
	}
	normalized, _, finalCommented, errNormalize := config.NormalizeConfigLayoutSilent(data, true)
	if errNormalize != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": errNormalize.Error()})
		return
	}
	for _, source := range [][]byte{data, rootUpdate} {
		if source == nil {
			continue
		}
		if errValidate := config.ValidateConfigSave(source, normalized); errValidate != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": errValidate.Error()})
			return
		}
	}
	data = normalized
	// Runtime-only ownership state is never sourced from an uploaded YAML document.
	if h.cfg != nil {
		next.Home = h.cfg.Home
	}
	if err = next.ValidateResourceAllowlists(); err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_config", "message": err.Error()})
		return
	}
	if h.authManager != nil {
		if err = h.authManager.CheckFlowControlConfig(next); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "flow_control_update_rejected", "message": err.Error()})
			return
		}
	} else if err = next.ValidateFlowControl(); err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_config", "message": err.Error()})
		return
	}
	// Save the validated canonical tree directly: projecting runtime defaults
	// back onto it loses explicit nulls, empty maps, and opaque plugin settings.
	// Upstream stage 2 writes compare-and-swap against the snapshot read above; a
	// concurrent writer surfacing here is the same stale-editor conflict as a
	// mismatched If-Match, so it gets the LTS revision answer (never an ETag-less 409).
	saved, errSave := config.WriteConfigFileCAS(h.configFilePath, onDisk, data)
	if errors.Is(errSave, config.ErrConfigFileChanged) {
		if current, errCurrent := config.ReadConfigFileSnapshot(h.configFilePath); errCurrent == nil {
			c.Header("ETag", configRevision(current.Bytes()))
		}
		c.JSON(http.StatusPreconditionFailed, gin.H{"error": "config_revision_conflict", "message": "Configuration changed; reload and review your changes before saving."})
		return
	}
	if errSave != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "write_failed", "message": errSave.Error()})
		return
	}
	// Emit migration warnings only after the migrated document is persisted
	// and only for sections whose archived comment block is in the written document.
	config.WarnUnrecognizedV8Sections(config.FilterArchivedV8Sections(data, commentedSections))
	config.WarnUnrecognizedV8Sections(finalCommented)
	// Runtime-only ownership state is never sourced from an uploaded YAML document.
	prevSecretHash := ""
	if h.cfg != nil {
		next.Home = h.cfg.Home
		prevSecretHash = h.cfg.RemoteManagement.SecretKey
	}
	next.SourceHash = saved.SourceHash()
	h.cfg = next
	if prevSecretHash != next.RemoteManagement.SecretKey {
		h.authCache.invalidate()
	}
	snapshot := h.reloadSnapshotConfigLocked()
	h.reloadConfigAfterManagementSaveAsync(c.Request.Context(), snapshot)
	// Secret rotation invalidates cached management credentials (upstream 51b98e746).
	// LTS keeps its explicit no-ETag response; the disk-read ETag logic stays out.
	c.Header("ETag", "")
	useConfigServerID(c, id)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "config-version": 8, "server-id": id})
}

func configV8RawYAMLRequested(c *gin.Context) bool {
	if c == nil {
		return false
	}
	raw := strings.TrimSpace(c.Query("raw"))
	return strings.EqualFold(raw, "true") || raw == "1"
}

func rawConfigServerID(raw []byte, fallback string) string {
	doc, errDecode := config.DecodeFirstConfigDocument(raw)
	if errDecode != nil || doc == nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fallback
	}
	id, errID := config.ProjectConfigServerID(doc.Content[0], fallback)
	if errID != nil || id == "" {
		return fallback
	}
	return id
}

func configYAMLContentType(data []byte) string {
	if bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		return "application/yaml; charset=utf-16"
	}
	return "application/yaml; charset=utf-8"
}

func configV8StringMapKeys(node *yaml.Node) bool {
	return configV8StringMapKeysVisit(node, map[*yaml.Node]struct{}{})
}

// configV8StringMapKeysVisit checks each alias target once. It runs before value.Decode, so it
// must not re-expand shared anchors that Decode's alias-ratio guard would otherwise reject.
func configV8StringMapKeysVisit(node *yaml.Node, seen map[*yaml.Node]struct{}) bool {
	if node == nil {
		return true
	}
	if node.Kind == yaml.AliasNode {
		if _, ok := seen[node.Alias]; ok {
			return true
		}
		seen[node.Alias] = struct{}{}
		return configV8StringMapKeysVisit(node.Alias, seen)
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Tag != "!!str" || !configV8StringMapKeysVisit(node.Content[i+1], seen) {
				return false
			}
		}
		return true
	}
	for _, child := range node.Content {
		if !configV8StringMapKeysVisit(child, seen) {
			return false
		}
	}
	return true
}

var v8ICEServersPath = []string{"oauth", "providers", "codex", "live-media-relay", "ice-servers"}

// JSON reads redact TURN secrets. Preserve omitted credentials when a client
// writes that JSON back, matching by endpoint rather than array position so a
// changed URL cannot inherit credentials for a different server. Explicit empty
// strings/null clear a secret; YAML writes retain full replacement semantics.
// When several stored servers share the same URL list and the write adds or
// removes entries for that list, redacted JSON can no longer tell which entry
// survived, so omitted secrets are rejected instead of guessing. An unchanged
// count keeps the order-preserving round trip.
func preserveV8TURNSecrets(root, before *yaml.Node) error {
	next := configV8Node(root, v8ICEServersPath)
	previous := configV8Node(before, v8ICEServersPath)
	if next == nil || previous == nil || next.Kind != yaml.SequenceNode || previous.Kind != yaml.SequenceNode {
		return nil
	}
	urlCounts := make(map[string]int, len(previous.Content))
	for _, old := range previous.Content {
		var previousURLs []string
		if oldURLs := configV8Node(old, []string{"urls"}); oldURLs != nil && oldURLs.Decode(&previousURLs) == nil {
			urlCounts[strings.Join(previousURLs, "\x00")]++
		}
	}
	nextCounts := make(map[string]int, len(next.Content))
	for _, server := range next.Content {
		var nextURLs []string
		if urls := configV8Node(server, []string{"urls"}); urls != nil && urls.Decode(&nextURLs) == nil {
			nextCounts[strings.Join(nextURLs, "\x00")]++
		}
	}
	matched := make([]bool, len(previous.Content))
	for _, server := range next.Content {
		urls := configV8Node(server, []string{"urls"})
		if urls == nil {
			continue
		}
		var newURLs []string
		if urls.Decode(&newURLs) != nil {
			continue
		}
		omitsSecret := configV8Node(server, []string{"username"}) == nil || configV8Node(server, []string{"credential"}) == nil
		key := strings.Join(newURLs, "\x00")
		if omitsSecret && urlCounts[key] > 1 && nextCounts[key] != urlCounts[key] {
			return fmt.Errorf("multiple stored ICE servers share urls %v; provide username and credential explicitly or use the YAML endpoint", newURLs)
		}
		for i, old := range previous.Content {
			if matched[i] {
				continue
			}
			oldURLs := configV8Node(old, []string{"urls"})
			var previousURLs []string
			if oldURLs == nil || oldURLs.Decode(&previousURLs) != nil || !reflect.DeepEqual(newURLs, previousURLs) {
				continue
			}
			matched[i] = true
			for _, name := range []string{"username", "credential"} {
				if configV8Node(server, []string{name}) == nil {
					if secret := configV8Node(old, []string{name}); secret != nil {
						server.Content = append(server.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, cloneConfigV8Node(secret))
					}
				}
			}
			break
		}
	}
	return nil
}

func promoteNullYAMLMappingNode(node *yaml.Node) {
	if node != nil && node.Kind == yaml.ScalarNode && node.ShortTag() == "!!null" {
		node.Kind = yaml.MappingNode
		node.Tag = "!!map"
		node.Value = ""
		node.Style = 0
	}
}

func configV8Node(root *yaml.Node, parts []string) *yaml.Node {
	for _, part := range parts {
		if root == nil || root.Kind != yaml.MappingNode {
			return nil
		}
		var next *yaml.Node
		for i := 0; i < len(root.Content); i += 2 {
			if root.Content[i].Value == part {
				next = root.Content[i+1]
				break
			}
		}
		root = next
	}
	return root
}

// deleteConfigV8Path prunes only empty ancestors of the removed field. Other
// explicit empty maps can carry inheritance or plugin semantics and stay intact.
func deleteConfigV8Path(root *yaml.Node, parts []string) bool {
	if root == nil || root.Kind != yaml.MappingNode || len(parts) == 0 {
		return false
	}
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value != parts[0] {
			continue
		}
		if len(parts) > 1 {
			child := root.Content[i+1]
			if !deleteConfigV8Path(child, parts[1:]) {
				return false
			}
			if len(child.Content) > 0 {
				return true
			}
		}
		root.Content = append(root.Content[:i], root.Content[i+2:]...)
		return true
	}
	return false
}

func cloneConfigV8Node(node *yaml.Node) *yaml.Node {
	copy := *node
	copy.Content = make([]*yaml.Node, len(node.Content))
	for i, child := range node.Content {
		copy.Content[i] = cloneConfigV8Node(child)
	}
	return &copy
}

// Unlike JSON merge-patch, null is retained: optional key overrides use it to
// inherit the group value. DELETE is the explicit field-removal operation.
func mergeConfigV8Patch(dst, src *yaml.Node) {
	if dst.Kind != yaml.MappingNode || src.Kind != yaml.MappingNode {
		if dst.Kind == yaml.ScalarNode && src.Kind == yaml.ScalarNode {
			copy := *src
			copy.HeadComment, copy.LineComment, copy.FootComment = dst.HeadComment, dst.LineComment, dst.FootComment
			*dst = copy
			return
		}
		*dst = *src
		return
	}
	for i := 0; i < len(src.Content); i += 2 {
		key, value := src.Content[i], src.Content[i+1]
		if old := configV8Node(dst, []string{key.Value}); old != nil {
			mergeConfigV8Patch(old, value)
		} else {
			dst.Content = append(dst.Content, key, value)
		}
	}
}
