package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"queryza/internal/api"
	"queryza/internal/auth"
	"queryza/internal/backup"
	"queryza/internal/cluster"
	"queryza/internal/config"
	"queryza/internal/crawler"
	"queryza/internal/index"
	"queryza/internal/search"
	"queryza/internal/store"
)

// version 由构建时 -ldflags "-X main.version=..." 注入
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "打印版本号并退出")
	cfgPath := flag.String("config", "configs/config.yaml", "配置文件")
	role := flag.String("role", "", "角色: standalone|master|node")
	nodeID := flag.String("node-id", "", "节点 ID")
	addr := flag.String("addr", "", "监听地址，如 :8080")
	adminPath := flag.String("admin-path", "", "管理后台路径")
	masterAddr := flag.String("master", "", "主节点地址（node 角色），多个用逗号分隔")
	advertise := flag.String("advertise", "", "本节点对外地址（用于注册）")
	token := flag.String("token", "", "加入令牌（首次加入集群）")
	secret := flag.String("secret", "", "节点通信密钥")
	replica := flag.Int("replica", 0, "每个域名的副本数（主节点）")
	skipNotice := flag.Bool("skip-notice", false, "跳过首次启动的使用提示，不等回车（非交互环境自动跳过）")
	// 旧参数保留为别名：0.2.x 的 systemd 单元 / 启动脚本里可能已经写了它，
	// 未知参数会让 flag 解析直接退出，不该因为改个名字就把在跑的实例停掉。
	acceptTermsLegacy := flag.Bool("accept-terms", false, "已废弃，等同 -skip-notice（保留兼容旧脚本）")
	flag.Parse()

	if *showVersion {
		println("queryza " + version)
		return
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	if *role != "" {
		cfg.Cluster.Role = *role
	}
	if *nodeID != "" {
		cfg.Cluster.NodeID = *nodeID
	} else if cfg.Cluster.Role == "node" && cfg.Cluster.NodeID == "node-local" {
		cfg.Cluster.NodeID = "node-" + randSuffix()
	}
	if *addr != "" {
		cfg.Server.Addr = *addr
	}
	if *adminPath != "" {
		cfg.Server.AdminPath = normalizePath(*adminPath)
	}
	if *masterAddr != "" {
		cfg.Cluster.MasterAddrs = splitList(*masterAddr)
		cfg.Cluster.MasterAddr = cfg.Cluster.MasterAddrs[0]
	}
	if *token != "" {
		cfg.Cluster.Token = *token
	}
	if *secret != "" {
		cfg.Cluster.Secret = *secret
	}
	if *replica > 0 {
		cfg.Cluster.ReplicaFactor = *replica
	}
	if *advertise != "" {
		cfg.Cluster.AdvertiseAddr = *advertise
	}
	if cfg.Cluster.AdvertiseAddr == "" {
		cfg.Cluster.AdvertiseAddr = "http://127.0.0.1" + cfg.Server.Addr
	}
	cfg.Cluster.Version = version
	cfg.ApplyNodeOverride(cfg.Cluster.NodeID)

	db, err := store.OpenDB(cfg.Database.Engine, cfg.Database.DSN, cfg.Database.MaxOpenConns, cfg.Database.MaxIdleConns, cfg.Database.ConnMaxLifetime)
	if err != nil {
		log.Fatalf("数据库: %v", err)
	}
	// db 节点：建表语句由主节点生成、本节点执行（见 cluster.FetchDDL）。
	// 其余角色保持本地迁移，单机可直接跑起来。
	if cfg.Cluster.Role == "db" {
		applyDDLFromMaster(cfg, db)
	} else if err := db.Migrate(); err != nil {
		log.Fatalf("初始化数据库: %v", err)
	}
	// 首次启动打印一次使用提示：说明作者对预期用途的立场，回车继续。
	// 不是许可条件——MIT 许可下没有「同意后才能用」这回事，这里也不拦启动。
	showUsageNotice(db, *skipNotice || *acceptTermsLegacy, cfg.Cluster.NodeID)
	// 自定义 UA 缺少机器人标识时给一条警告：能抓，但站点认不出你是谁
	if w := crawler.UAWarning(cfg.Crawler.UAOverride, uaPoolOf(cfg)); w != "" {
		log.Printf("警告: %s", w)
	}

	// 缓存后端：默认 QZCACHE（自研嵌入式分片缓存），可选 memory / redis。
	// 配置的后端不可用时逐级降级（qzcache -> memory）而不是直接退出——
	// 缓存里的数据都能从存储层重算，不该成为单点。
	cEngine, cAddr, cPass, cDB, cPool := cfg.CacheEndpoint()
	cache, err := store.OpenCache(store.CacheConfig{
		Engine: cEngine, Addr: cAddr, Password: cPass, DB: cDB, PoolSize: cPool,
	})
	if err != nil {
		log.Printf("警告: 缓存后端 %s 不可用，降级为 qzcache: %v", cEngine, err)
		cache, err = store.OpenCache(store.CacheConfig{Engine: "qzcache"})
		if err != nil {
			log.Printf("警告: qzcache 不可用，降级为 memory: %v", err)
			cache, _ = store.OpenCache(store.CacheConfig{Engine: "memory"})
		}
	}
	log.Printf("缓存后端: %s", cache.Kind())

	if rc := db.GetConfig("runtime_config", ""); rc != "" {
		cfg.ApplyRuntimeJSON(rc)
	}

	// 运行时配置里的全局向量配置优先于配置文件
	cfg.Embedding = cfg.GlobalEmbedding()
	embedder := index.NewEmbedder(cfg.Embedding)
	indexer := index.NewIndexer(db, cache, cfg.Limits, embedder)
	searcher := search.New(db, cache, cfg.Search, embedder, cfg.Cluster.NodeID)
	// 内存倒排索引：后台全量加载，就绪后检索走内存
	memIdx := index.NewMemIndex(cfg.Limits.MaxMemDocs)
	indexer.SetMemIndex(memIdx)
	searcher.SetMemIndex(memIdx)
	go memIdx.Build(db)
	// HNSW 向量索引：模型就绪后后台建图，建好前检索自动回退
	vecIdx := index.NewVecIndex(cfg.Limits.MaxVectors)
	indexer.SetVectorIndex(vecIdx)
	searcher.SetVectorIndex(vecIdx)
	searcher.SetHotCacheMax(int64(cfg.Limits.MaxHotCache))

	proxies := loadProxies(db, cfg)
	cr := crawler.New(cfg, db, cache, cfg.Cluster.NodeID, proxies, indexer)

	master := cluster.NewMaster(cfg, db, searcher)
	selfCfg := func() string {
		snap := cfg.SelfConfig()
		if indexer != nil {
			snap["embedding_status"] = indexer.Embedder().Status()
		}
		b, _ := json.Marshal(snap)
		return string(b)
	}
	master.Register(cluster.RegisterReq{
		NodeID: cfg.Cluster.NodeID, Name: cfg.Cluster.NodeName, Addr: cfg.Cluster.PeerEndpoint(),
		Role: cfg.Cluster.Role, Weight: cfg.Cluster.Weight, DocCount: 0, Config: selfCfg(), Version: version,
	})
	// 域名按主副本归属：只有主副本负责抓取与入库
	cr.SetOwnership(master)

	// 后台「节点管理」里设置的独立配置：启动时全量应用，运行时每 20 秒轮询热更
	lastCfgFp, lastEmbFp := applyNodeOverride(db, cfg, cr, indexer, searcher)
	var lastPeerFp string

	ctx, stopContext := context.WithCancel(context.Background())
	defer stopContext()
	if cfg.Cluster.Role != "node" {
		go watchNodeOverride(ctx, db, cfg, cr, indexer, searcher, lastCfgFp, lastEmbFp)
	}
	go index.KeepVecIndex(ctx, vecIdx, db, embedder)
	go indexer.StartAutoBackfill(ctx)
	go master.StartMaintenance(ctx)
	go func() {
		if n := master.BackfillAssignments(ctx); n > 0 {
			log.Printf("已为 %d 个存量域名建立副本分配", n)
		}
	}()

	adminUser := envOr("QZ_ADMIN_USER", "admin")
	adminPass := envOr("QZ_ADMIN_PASS", "")
	if adminPass == "" {
		adminPass = envOr("QZ_ADMIN_PASSWORD", "") // 兼容打包脚本里的旧变量名
	}
	if adminPass == "" {
		adminPass = "admin123"
	}
	keys := auth.NewManager(db, cache)
	adminAuth := auth.NewAdminAuth(adminUser, adminPass, 24)

	srv := api.NewServer(cfg, db, cache, cr, indexer, searcher, master, keys, adminAuth, nil)

	// 节点间数据备份：默认只在手动触发时执行，自动互备由 backup_policy 打开。
	// 推送目标是别的节点（不是自己去爬），副本节点由此拿到可用数据。
	bk := backup.New(db, cfg.Cluster.NodeID, cfg.Cluster.Secret, cfg.Cluster.PeerEndpoint())
	srv.SetBackup(bk)
	// 首次启动把配置文件里的策略落库，之后以后台保存的为准（配置改了也不会悄悄覆盖运行中的选择）
	if db.GetConfig("backup_policy", "") == "" {
		_ = bk.SavePolicy(backup.Policy{
			Auto: cfg.Backup.Auto, IntervalSec: cfg.Backup.IntervalSec,
			TargetNode: cfg.Backup.TargetNode, Domains: cfg.Backup.Domains, MaxDocs: cfg.Backup.MaxDocs,
		})
	}
	log.Printf("数据备份: 自动互备=%v（目标=%q，间隔=%ds）",
		bk.LoadPolicy().Auto, bk.LoadPolicy().TargetNode, bk.LoadPolicy().IntervalSec)
	go bk.StartAuto(ctx)

	// 子节点：先领取密钥，再按主地址表注册并保持心跳
	if (cfg.Cluster.Role == "node" || cfg.Cluster.Role == "db") && len(cfg.Cluster.MasterAddrs) > 0 {
		agent := cluster.NewAgent(cfg, cfg.Cluster.AdvertiseAddr)
		srv.SetAgent(agent)
		// 归属表落库：节点库没有分配表会误把自己当所有域名的主副本，导致重复抓全站
		agent.SetOwnedApplier(master.SyncOwned)
		go func() {
			if agent.Secret() == "" {
				if err := agent.Enroll(ctx); err != nil {
					log.Printf("加入集群失败: %v", err)
				} else {
					log.Printf("已领取节点密钥，节点 ID=%s", cfg.Cluster.NodeID)
				}
			}
			report := func() {
				dc := countOwned(db, cfg.Cluster.NodeID)
				if err := agent.Register(ctx, dc, selfCfg()); err != nil {
					log.Printf("注册失败，尝试下一个主节点地址: %v", err)
				}
			}
			if err := agent.SyncOwned(ctx); err != nil {
				log.Printf("同步归属失败: %v", err)
			}
			report()

			interval := time.Duration(cfg.Cluster.HeartbeatSec) * time.Second
			if interval <= 0 {
				interval = 10 * time.Second
			}
			t := time.NewTicker(interval)
			defer t.Stop()
			prefer := time.NewTicker(60 * time.Second)
			defer prefer.Stop()
			tick := 0
			for {
				select {
				case <-ctx.Done():
					return
				case <-prefer.C:
					// 定期回到地址表首位，主入口恢复后切回去
					agent.ResetPreference()
					report()
				case <-t.C:
					tick++
					if err := agent.SyncOwned(ctx); err != nil {
						log.Printf("同步归属失败: %v", err)
					}
					dc := countOwned(db, cfg.Cluster.NodeID)
					// 每 6 次心跳（约 1 分钟）统计一次各域名文档量，超容量由主节点拆片
					var domainDocs map[string]int
					if tick%6 == 0 {
						domainDocs = domainDocCounts(db, cfg.Cluster.ShardDocsPerNode/2)
					}
					resp, herr := agent.Heartbeat(ctx, dc, selfCfg(), domainDocs)
					if herr != nil {
						log.Printf("心跳失败: %v", herr)
					} else {
						applyHeartbeatConfig(resp, cfg, cr, indexer, &lastEmbFp)
						applyPeers(db, resp.Peers, &lastPeerFp)
					}
				}
			}
		}()
	}

	// 自动开始抓取
	if cfg.Crawler.AutoStart {
		go func() {
			time.Sleep(1 * time.Second)
			ctx := context.Background()
			if _, err := cr.LoadSeeds(ctx); err != nil {
				log.Printf("加载种子失败: %v", err)
				return
			}
			// 从发现域名池恢复：抓过的站点继续抓，不回到原始种子重来
			if n := cr.LoadDiscovered(ctx); n > 0 {
				log.Printf("发现域名池补种入队 %d 条", n)
			}
			cr.Run(ctx)
		}()
	}

	httpSrv := &http.Server{
		Addr:         cfg.Server.Addr,
		Handler:      srv.Handler(),
		ReadTimeout:  time.Duration(cfg.Server.ReadTimeoutSec) * time.Second,
		WriteTimeout: time.Duration(cfg.Server.WriteTimeoutSec) * time.Second,
	}

	go func() {
		log.Printf("========================================")
		log.Printf(" Queryza v%s 已启动  角色=%s 节点=%s", version, cfg.Cluster.Role, cfg.Cluster.NodeID)
		log.Printf(" 服务端口: %s", cfg.Server.Addr)
		log.Printf(" 管理后台: %s", cfg.Server.AdminPath)
		log.Printf(" 登录账号: %s", adminUser)
		if adminPass == "admin123" {
			log.Printf(" 警告: 正在使用默认管理员密码，公网部署请设置 QZ_ADMIN_PASS 环境变量")
		}
		log.Printf("========================================")
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP 服务: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	httpSrv.Shutdown(ctx)
	log.Println("已退出")
}

// applyNodeOverride 读取后台保存的本节点独立配置并应用（启动时全量生效）。
// 返回抓取配置与向量配置的指纹，供运行时轮询比对。
func applyNodeOverride(db *store.DB, cfg *config.Config, cr *crawler.Crawler, ix *index.Indexer, se *search.Searcher) (string, string) {
	emb := cfg.EmbeddingFor(config.NodeOverride{})
	fp := ""
	raw := db.GetConfig("node_override", "")
	if raw != "" {
		var all map[string]config.NodeOverride
		if json.Unmarshal([]byte(raw), &all) == nil {
			if o, ok := all[cfg.Cluster.NodeID]; ok {
				cfg.ApplyValues(o)
				emb = cfg.Embedding
				b, _ := json.Marshal(o)
				fp = string(b)
			}
		}
	}
	if cr != nil {
		cr.SetConcurrency(cfg.Crawler.Concurrency)
		cr.SetInflightCap(cfg.Crawler.MaxInflightResolved())
		cr.SetPerDomainIntervalMS(cfg.Crawler.PerDomainIntervalMS)
		cr.SetMaxPages(cfg.Crawler.MaxPagesPerRun)
		cr.SetAllowHTTP(cfg.Crawler.AllowHTTP)
		cr.SetAllowExpiredCert(cfg.Crawler.AllowExpiredCert)
		cr.SetProxies(loadProxies(db, cfg))
	}
	if ix != nil {
		ix.Embedder().Reload(emb)
	}
	if se != nil {
		se.SetHotCacheMax(int64(cfg.Limits.MaxHotCache))
	}
	log.Printf("已应用节点独立配置: 并发=%d(瞬时上限=%d) 同域间隔=%dms 单次上限=%d 热门缓存=%d 向量=%s/%s",
		cfg.Crawler.Concurrency, cfg.Crawler.MaxInflightResolved(), cfg.Crawler.PerDomainIntervalMS,
		cfg.Crawler.MaxPagesPerRun, cfg.Limits.MaxHotCache, emb.Provider, emb.Model)
	eb, _ := json.Marshal(emb)
	return fp, string(eb)
}

// watchNodeOverride 轮询后台下发的节点配置：抓取参数走原子热更，
// 向量配置交给 Manager 在后台重载，避免与检索协程争用配置结构。
func watchNodeOverride(ctx context.Context, db *store.DB, cfg *config.Config, cr *crawler.Crawler,
	ix *index.Indexer, se *search.Searcher, last, lastEmb string) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		raw := db.GetConfig("node_override", "")
		if raw != "" {
			var all map[string]config.NodeOverride
			if json.Unmarshal([]byte(raw), &all) == nil {
				if o, ok := all[cfg.Cluster.NodeID]; ok {
					b, _ := json.Marshal(o)
					fp := string(b)
					if fp != last {
						last = fp
						if cr != nil {
							if o.Concurrency != nil {
								cr.SetConcurrency(*o.Concurrency)
							}
							if o.PerDomainIntervalMS != nil {
								cr.SetPerDomainIntervalMS(*o.PerDomainIntervalMS)
							}
							if o.MaxPagesPerRun != nil {
								cr.SetMaxPages(*o.MaxPagesPerRun)
							}
							if o.AllowHTTP != nil {
								cr.SetAllowHTTP(*o.AllowHTTP)
							} else {
								cr.SetAllowHTTP(cfg.GlobalAllowHTTP())
							}
							if o.AllowExpiredCert != nil {
								cr.SetAllowExpiredCert(*o.AllowExpiredCert)
							} else {
								cr.SetAllowExpiredCert(cfg.GlobalAllowExpiredCert())
							}
						}
						if se != nil && o.MaxHotCache != nil && *o.MaxHotCache >= 0 {
							cfg.Limits.MaxHotCache = *o.MaxHotCache
							se.SetHotCacheMax(int64(*o.MaxHotCache))
						}
						log.Printf("节点配置已更新（后台下发）: %s", fp)
					}
				}
			}
		}
		// 向量配置单独比对：切到「继承」时也要恢复全局配置
		o := config.NodeOverride{}
		if raw != "" {
			var all map[string]config.NodeOverride
			if json.Unmarshal([]byte(raw), &all) == nil {
				o = all[cfg.Cluster.NodeID]
			}
		}
		emb := cfg.EmbeddingFor(o)
		eb, _ := json.Marshal(emb)
		if string(eb) != lastEmb {
			lastEmb = string(eb)
			if ix != nil {
				ix.Embedder().Reload(emb)
			}
			log.Printf("向量配置已更新（后台下发）: provider=%s model=%s threads=%d", emb.Provider, emb.Model, emb.Threads)
		}
	}
}

// applyHeartbeatConfig 应用主节点随心跳下发的节点配置。
// 子节点不直接读主节点的数据库，所有独立配置都以心跳为准。
// applyPeers 把主节点下发的节点表写入本地库。
// 节点间备份是直连的：接收方要验证发送方签名，就必须知道对方的密钥；
// 节点自己的库里没有别的节点记录，靠心跳同步补上。指纹没变就不重复写库。
func applyPeers(db *store.DB, peers []cluster.Peer, lastFp *string) {
	if len(peers) == 0 {
		return
	}
	parts := make([]string, 0, len(peers))
	for _, p := range peers {
		parts = append(parts, p.NodeID+"|"+p.Addr+"|"+p.Role)
	}
	fp := strings.Join(parts, ",")
	if fp == *lastFp {
		return
	}
	*lastFp = fp
	for _, p := range peers {
		if p.NodeID == "" {
			continue
		}
		_, err := db.Exec(`
			INSERT INTO nodes(node_id,name,addr,role,status,weight,enabled,secret,is_self)
			VALUES(?,?,?,?,'online',1,1,?,0)
			ON DUPLICATE KEY UPDATE name=VALUES(name),addr=VALUES(addr),role=VALUES(role),
			 secret=VALUES(secret),enabled=1`,
			p.NodeID, p.Name, p.Addr, p.Role, p.Secret)
		if err != nil {
			log.Printf("同步节点表失败(%s): %v", p.NodeID, err)
			return
		}
	}
	log.Printf("已同步 %d 个节点的通信信息", len(peers))
}

func applyHeartbeatConfig(resp cluster.HeartbeatResp, cfg *config.Config, cr *crawler.Crawler,
	ix *index.Indexer, lastEmb *string) {
	var global config.EmbeddingConfig
	if resp.EmbeddingGlobal != nil {
		global = *resp.EmbeddingGlobal
		cfg.SetGlobalEmbedding(global)
	} else {
		global = cfg.GlobalEmbedding()
	}
	var o config.NodeOverride
	if resp.Override != nil {
		o = *resp.Override
	}
	if o.Concurrency != nil && *o.Concurrency > 0 {
		cr.SetConcurrency(*o.Concurrency)
	}
	if o.PerDomainIntervalMS != nil && *o.PerDomainIntervalMS >= 0 {
		cr.SetPerDomainIntervalMS(*o.PerDomainIntervalMS)
	}
	if o.MaxPagesPerRun != nil && *o.MaxPagesPerRun >= 0 {
		cr.SetMaxPages(*o.MaxPagesPerRun)
	}
	// 先应用主节点下发的全局开关，再用本节点独立覆盖（若有）
	if resp.AllowHTTP != nil {
		cr.SetAllowHTTP(*resp.AllowHTTP)
	}
	if resp.AllowExpiredCert != nil {
		cr.SetAllowExpiredCert(*resp.AllowExpiredCert)
	}
	if o.AllowHTTP != nil {
		cr.SetAllowHTTP(*o.AllowHTTP)
	}
	if o.AllowExpiredCert != nil {
		cr.SetAllowExpiredCert(*o.AllowExpiredCert)
	}
	emb := config.EmbeddingFrom(global, o)
	b, _ := json.Marshal(emb)
	if string(b) == *lastEmb {
		return
	}
	*lastEmb = string(b)
	cfg.Embedding = emb
	if ix != nil && ix.Embedder() != nil {
		ix.Embedder().Reload(emb)
	}
	log.Printf("心跳配置已更新: 向量=%s/%s 线程=%d", emb.Provider, emb.Model, emb.Threads)
}

func loadProxyGroup(db *store.DB, name string) []string {
	if name == "" {
		return nil
	}
	raw := db.GetConfig("proxy_groups", "")
	if raw == "" {
		return nil
	}
	var groups map[string][]string
	if err := json.Unmarshal([]byte(raw), &groups); err != nil {
		return nil
	}
	return groups[name]
}

// loadProxies 计算节点启动时生效的代理列表：DB 代理组 > 配置文件的代理组 > 直连池。
// applyDDLFromMaster db 节点建表：向主节点要语句，自己在本地库执行。
// 拿不到（主节点还没起来 / 尚未领取密钥）就回退本地 schema，保证节点不会起不来。
func applyDDLFromMaster(cfg *config.Config, db *store.DB) {
	masters := append([]string{}, cfg.Cluster.MasterAddrs...)
	if len(masters) == 0 && cfg.Cluster.MasterAddr != "" {
		masters = []string{cfg.Cluster.MasterAddr}
	}
	eng := store.NormalizeEngine(cfg.Database.Engine)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	stmts, err := cluster.FetchDDL(ctx, masters, cfg.Cluster.NodeID, cfg.Cluster.Secret, eng)
	if err != nil || len(stmts) == 0 {
		log.Printf("db 节点未取到主节点建表语句（%v），回退本地 schema", err)
		if e := db.Migrate(); e != nil {
			log.Fatalf("初始化数据库: %v", e)
		}
		return
	}
	for _, s := range stmts {
		if _, e := db.Exec(s); e != nil {
			log.Printf("执行建表语句失败: %v\n%s", e, s)
		}
	}
	log.Printf("db 节点已按主节点下发的 %d 条 DDL 完成初始化（引擎=%s，共 %d 张表）",
		len(stmts), eng, len(store.TableNames()))
}

func loadProxies(db *store.DB, cfg *config.Config) []string {
	// 代理池默认关闭：没显式打开就一律直连，配了列表也不生效。
	if !cfg.Crawler.ProxyEnabled {
		return nil
	}
	if name := cfg.Crawler.ProxyGroup; name != "" {
		if list := loadProxyGroup(db, name); len(list) > 0 {
			return list
		}
		if list, ok := cfg.Crawler.ProxyGroups[name]; ok && len(list) > 0 {
			return list
		}
	}
	return cfg.Crawler.Proxies
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func normalizePath(p string) string {
	if p == "" {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return strings.TrimSuffix(p, "/")
}

// countOwned 统计本节点负责的域名下已入库的文档数
// countOwned 统计本节点已入库文档数。
// 节点库里的文档就是本节点自己抓的，不需要按 domain_replicas 过滤
// （节点库根本没有分配表，JOIN 会一直返回 0）。
// domainDocCounts 返回本库中超过阈值的域名文档量（最多 50 个），用于分片压力上报。
func domainDocCounts(db *store.DB, min int) map[string]int {
	if min < 500 {
		min = 500
	}
	rows, err := db.Query(`SELECT domain, COUNT(*) c FROM documents GROUP BY domain HAVING c > ? ORDER BY c DESC LIMIT 50`, min)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var d string
		var c int
		if rows.Scan(&d, &c) == nil && d != "" {
			out[d] = c
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func countOwned(db *store.DB, _ string) int64 {
	var n int64
	db.QueryRow(`SELECT COUNT(*) FROM documents`).Scan(&n)
	return n
}

// uaPoolOf 汇总自定义 UA（与 crawler 内部同口径：列表 + 兼容的单值）。
func uaPoolOf(cfg *config.Config) []string {
	pool := append([]string{}, cfg.Crawler.UserAgents...)
	if ua := strings.TrimSpace(cfg.Crawler.UserAgent); ua != "" {
		pool = append(pool, ua)
	}
	return pool
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func randSuffix() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b)
}
