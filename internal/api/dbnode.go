package api

// db 节点相关接口：
//   - /internal/ddl        主节点生成建表语句下发给节点，节点自己执行
//   - /api/v1/admin/databases  库归属：哪个库由哪个节点承载、算法在哪跑

import (
	"encoding/json"
	"net/http"
	"strings"

	"queryza/internal/store"
)

// handleDDL 下发目标引擎的建表语句。
// 表结构只在主节点定义（store/schema.go），节点不自己拍脑袋建表，
// 但执行动作必须在节点侧——节点连的是它自己的库。
func (s *Server) handleDDL(w http.ResponseWriter, r *http.Request) {
	engine := strings.TrimSpace(r.URL.Query().Get("engine"))
	if _, body, ok := s.requireInternal(w, r); !ok {
		return
	} else if len(body) > 0 {
		var req struct {
			Engine string `json:"engine"`
		}
		if json.Unmarshal(body, &req) == nil && req.Engine != "" {
			engine = req.Engine
		}
	}
	engine = strings.TrimSpace(engine)
	if engine == "" {
		engine = s.cfg.Database.Engine
	}
	eng := store.NormalizeEngine(engine)
	writeJSON(w, 200, map[string]interface{}{
		"engine":       eng,
		"tables":       store.TableNames(),
		"statements":   store.DDLStatements(eng),
		"generated_by": s.cfg.Cluster.NodeID,
	})
}

// aDatabases 库归属的查看与修改。
func (s *Server) aDatabases(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.db.ListDatabases(r.Context())
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		// 顺带把可选节点带出去，前端直接下拉选择
		nodes := []map[string]interface{}{}
		for _, n := range s.master.ListNodes() {
			nodes = append(nodes, map[string]interface{}{
				"node_id": n.NodeID, "name": n.Name, "role": n.Role,
				"status": n.Status, "doc_count": n.DocCount,
			})
		}
		if list == nil {
			list = []store.Database{}
		}
		writeJSON(w, 200, map[string]interface{}{
			"databases": list,
			"nodes":     nodes,
			"local": map[string]interface{}{
				"engine": s.cfg.Database.Engine,
				"role":   s.cfg.Cluster.Role,
			},
		})
		return

	case http.MethodPost:
		var body struct {
			Name        string `json:"name"`
			Engine      string `json:"engine"`
			OwnerNodeID string `json:"owner_node_id"`
			Role        string `json:"role"`
			Algo        *bool  `json:"algo"`
			DSNMasked   string `json:"dsn_masked"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, 400, "参数错误")
			return
		}
		if strings.TrimSpace(body.Name) == "" {
			writeErr(w, 400, "库名不能为空")
			return
		}
		algo := true
		if body.Algo != nil {
			algo = *body.Algo
		}
		x := store.Database{
			Name:        strings.TrimSpace(body.Name),
			Engine:      store.NormalizeEngine(body.Engine),
			OwnerNodeID: strings.TrimSpace(body.OwnerNodeID),
			Role:        body.Role,
			Algo:        algo,
			DSNMasked:   body.DSNMasked,
		}
		if err := s.db.UpsertDatabase(r.Context(), x); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]interface{}{
			"ok": true,
			"note": "已保存。归属节点即「跑算法的节点」：该库上的建表、索引与检索都落在它身上；" +
				"分片调整会在下次归属同步时生效。",
		})
		return

	case http.MethodDelete:
		name := r.URL.Query().Get("name")
		if name == "" {
			writeErr(w, 400, "缺少 name")
			return
		}
		if err := s.db.DeleteDatabase(r.Context(), name); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true})
		return
	}
	writeErr(w, 405, "方法不支持")
}
