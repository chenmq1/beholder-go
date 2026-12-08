package controller

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/beholder-daemon/internal/model"
	"github.com/beholder-daemon/internal/model/burnpair"
	modelcommon "github.com/beholder-daemon/internal/model/common"
	"github.com/beholder-daemon/internal/model/uniswapcallback"
	modelwl "github.com/beholder-daemon/internal/model/watchlist"
	"github.com/beholder-daemon/internal/service"
	"github.com/beholder-daemon/internal/service/common"
	"github.com/beholder-daemon/internal/service/getcode"
	instantcommon "github.com/beholder-daemon/internal/service/instant-common"
	"github.com/beholder-daemon/internal/service/watchlist"
	"github.com/beholder-daemon/internal/utils"
	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// BeholderController 处理 API 请求
type BeholderController struct {
	db              *gorm.DB
	publisher       *service.RabbitMQPublisher
	clients         map[string]*utils.Web3Client
	approvalInstant *instantcommon.ApprovalInstantService
	eventInstant    *instantcommon.EventInstantService
	txVerifyInstant *instantcommon.TxVerifyService
	watchlistSvc    *watchlist.Service
	getCodeService  *getcode.GetCodeService
}

// NewBeholderController 创建 BeholderController 实例
func NewBeholderController(db *gorm.DB, publisher *service.RabbitMQPublisher, clients map[string]*utils.Web3Client, getCodeService *getcode.GetCodeService) *BeholderController {
	return &BeholderController{
		db:              db,
		publisher:       publisher,
		clients:         clients,
		approvalInstant: instantcommon.NewApprovalInstantService(clients),
		eventInstant:    instantcommon.NewEventInstantService(clients, db),
		txVerifyInstant: instantcommon.NewTxVerifyService(clients, db),
		watchlistSvc:    watchlist.NewService(db, clients),
		getCodeService:  getCodeService,
	}
}

// RegisterRoutes 注册路由
func (c *BeholderController) RegisterRoutes(router *gin.Engine) {
	api := router.Group("/api")
	{
		// 合约代码相关路由
		api.GET("/code/:tokenAddress", c.getCodeByToken)
		// 仅获取已验证源代码（命中则落库 contract_code），供 capture 页 caller 地址展示
		api.GET("/contract/verified", c.getVerifiedCode)

		// 交易对相关路由
		pairs := api.Group("/pairs")
		{
			pairs.GET("/paged", c.getPairsPaged)
			pairs.GET("/tasks/paged", c.getPairsTasksPaged)
			pairs.POST("/tasks/send/:taskId", c.sendPairsTask)
			pairs.GET("/sync-burn/paged", c.getPairSyncBurnPaged)
			pairs.PATCH("/sync-burn/input", c.updatePairSyncBurnInput)
		}

		// 发送者相关路由
		senders := api.Group("/senders")
		{
			senders.GET("/paged", c.getSendersPaged)
			senders.GET("/tasks/paged", c.getSendersTasksPaged)
			senders.POST("/tasks/send/:taskId", c.sendSendersTask)
			senders.PATCH("/:address/status", c.updateSenderStatus)
		}

		// 即时事件查询（面向前端实时调用，不入库）
		instant := api.Group("/instant")
		{
			instant.GET("/approvals", c.getApprovals)
			instant.GET("/events", c.getEvents)
			instant.GET("/temp-events", c.getTempEvents)
			instant.POST("/tx-verify", c.postTxVerify)
		}

		// 通用任务发送：直接把前端组装的 JSON 投递到 MQ，不依赖预设的 taskMessages
		api.POST("/tasks/send", c.sendTaskMessage)
		// 续扫元信息：返回链上最新块 + 该 function 最近成功任务的 end_block + 建议区间
		api.GET("/collect/meta", c.getCollectMeta)

		// 函数调用监控（watchlist）
		wl := api.Group("/watchlist")
		{
			wl.GET("/function-calls", c.listFunctionCalls)
			wl.POST("/function-calls/refresh", c.refreshFunctionCalls)
		}

		// burn_event 直接查询（分页）
		api.GET("/burns/paged", c.getBurnsPaged)

		// solidary_sync_event 直接查询（分页）
		api.GET("/solidary-syncs/paged", c.getSolidarySyncsPaged)

		// solidary_mint_event 直接查询（分页）
		api.GET("/solidary-mints/paged", c.getSolidaryMintsPaged)

		// solidary_sync_event × burn_event_old 交集查询（分页）
		api.GET("/solidary-burn-cross/paged", c.getSolidaryBurnCrossPaged)

		// solidary_sync_event × pair_created_event 交集查询（分页）
		api.GET("/solidary-pair-created/paged", c.getSolidaryPairCreatedPaged)
	}
}

// sendTaskMessage 直接发送事件收集任务到 RabbitMQ（自由组装消息体，无需预设 taskId）
//
//	Body: {"function":"commonEvent","task":"collect","chainId":"2",
//	       "events":"approve,sync","startBlock":"120330184","endBlock":"120407424"}
//	function 必填（commonEvent/burn/pairCreated/...）；task 缺省 "collect"；
//	events 仅 commonEvent 需要（逗号分隔，从注册表选）；chainId 必填；
//	startBlock/endBlock 可选（缺省走增量续扫/最新区块）。
func (c *BeholderController) sendTaskMessage(ctx *gin.Context) {
	var msg map[string]interface{}
	if err := ctx.ShouldBindJSON(&msg); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// 基本校验：function / chainId 必填，且值为字符串（消费端按 string 断言）
	if msg["function"] == nil || msg["chainId"] == nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "function 和 chainId 必填"})
		return
	}
	if msg["task"] == nil {
		msg["task"] = "collect"
	}
	// 强制 chainId 为 string（消费端 strconv 读 string，传 number 会失败）
	msg["chainId"] = fmt.Sprintf("%v", msg["chainId"])
	if fn, _ := msg["function"].(string); fn == "commonEvent" {
		if msg["events"] == nil || msg["events"] == "" {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "commonEvent 必须提供 events（多选，逗号分隔）"})
			return
		}
	}

	if err := c.publisher.Publish(msg); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"message": "任务已发送", "payload": msg})
}

// getCollectMeta 返回某链/某 function 的续扫元信息，供发送页面一键填入区间：
//   - latestBlock：链上最新块
//   - lastEndBlock：该 function 最近成功任务（status=0）的 end_block（多个 callbackKey 取最大）
//   - suggestedStart：= lastEndBlock
//   - suggestedEnd：= lastEndBlock + MaxBlockPerTask，且不超过链上最新块
//
// Query: chainId（必填）、function（必填）、events（仅 commonEvent，逗号分隔）
func (c *BeholderController) getCollectMeta(ctx *gin.Context) {
	chainId, err := strconv.Atoi(ctx.DefaultQuery("chainId", "0"))
	if err != nil || chainId <= 0 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "缺少或非法的 chainId"})
		return
	}
	function := strings.TrimSpace(ctx.Query("function"))
	if function == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "缺少 function"})
		return
	}

	keys := callbackKeysForFunction(function, ctx.Query("events"))
	if len(keys) == 0 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "未知 function: " + function})
		return
	}

	// 链上最新块
	client, ok := c.clients[utils.ChainNameById(chainId)]
	if !ok || client == nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("找不到 chainId %d 的客户端", chainId)})
		return
	}
	latest, err := client.EthClient.BlockNumber(context.Background())
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "获取链上最新块失败: " + err.Error()})
		return
	}

	// 各 callbackKey 最近成功任务的最大 end_block（与 ProcessTask 续扫定位一致）
	var lastEnd uint64
	for _, k := range keys {
		var task uniswapcallback.SwapCallbackTask
		if e := c.db.Where("chain_id = ? AND status = 0 AND callback_key = ?", chainId, k).
			Order("end_block DESC").First(&task).Error; e == nil && task.EndBlock > lastEnd {
			lastEnd = task.EndBlock
		}
	}

	suggestedStart := lastEnd
	suggestedEnd := lastEnd + uint64(common.MaxBlockPerTask)
	if suggestedEnd > latest {
		suggestedEnd = latest
	}

	ctx.JSON(http.StatusOK, gin.H{
		"latestBlock":    latest,
		"lastEndBlock":   lastEnd,
		"suggestedStart": suggestedStart,
		"suggestedEnd":   suggestedEnd,
	})
}

// callbackKeysForFunction 按 function（及 commonEvent 的 events 子集）返回对应的续扫 callbackKey 列表，
// 与 EventCollectService.ProcessTask 的续扫定位逻辑保持一致。
func callbackKeysForFunction(function, eventsStr string) []string {
	switch function {
	case "commonEvent":
		const base = "commonEvent"
		// commonevent 注册表的全集（与 common/commonevent 保持一致）
		full := map[string]bool{"approve": true, "pairCreated": true, "swapV2": true, "swapV3": true, "sync": true}
		set := map[string]bool{}
		for _, p := range strings.Split(eventsStr, ",") {
			if n := strings.TrimSpace(p); n != "" {
				set[n] = true
			}
		}
		if len(set) == 0 {
			return []string{base}
		}
		names := make([]string, 0, len(set))
		for n := range set {
			names = append(names, n)
		}
		sort.Strings(names)
		// 选中全集时用 base，否则 base + ":" + 排序后的事件名（与 ProcessTask 一致）
		if len(names) == len(full) {
			return []string{base}
		}
		return []string{base + ":" + strings.Join(names, "+")}
	case "solidarySyncAndPairCreated":
		// 聚合触发实际跑 solidarySync 与 pairCreated 两个服务，取两者最近成功位置的较大值
		return []string{"solidarySync", "pairCreated"}
	case "approve":
		return []string{"approval"}
	case "mint":
		return []string{"mint"}
	case "burn":
		return []string{"burn"}
	case "pairCreated":
		return []string{"pairCreated"}
	case "swapV2":
		return []string{"swapV2"}
	case "swapV3":
		return []string{"swapV3"}
	case "sync":
		return []string{"sync"}
	case "solidarySync":
		return []string{"solidarySync"}
	case "solidaryMint":
		return []string{"solidaryMint"}
	}
	return nil
}

// getApprovals 即时查询指定 token 的 Approval 事件（按 spender 去重，不入库，直接返回前端）
//
//	Query: chainId（默认 1）、tokenAddress（必填）、startBlock（可选）、endBlock（可选）
func (c *BeholderController) getApprovals(ctx *gin.Context) {
	chainId, err := strconv.Atoi(ctx.DefaultQuery("chainId", "1"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "chainId 参数无效"})
		return
	}
	tokenAddress := ctx.Query("tokenAddress")
	if tokenAddress == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "tokenAddress 参数必填"})
		return
	}

	var startBlock, endBlock uint64
	if sb := ctx.Query("startBlock"); sb != "" {
		if startBlock, err = strconv.ParseUint(sb, 10, 64); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "startBlock 参数无效"})
			return
		}
	}
	if eb := ctx.Query("endBlock"); eb != "" {
		if endBlock, err = strconv.ParseUint(eb, 10, 64); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "endBlock 参数无效"})
			return
		}
	}

	results, scannedStart, scannedEnd, err := c.approvalInstant.GetApprovals(ctx.Request.Context(), chainId, tokenAddress, startBlock, endBlock)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{
		"chainId":      chainId,
		"tokenAddress": tokenAddress,
		"count":        len(results),
		"scannedStart": scannedStart,
		"scannedEnd":   scannedEnd,
		"content":      results,
	})
}

// getEvents 即时通用事件查询（按用户指定 topic0/1/2 与 address 过滤，可选单字段去重，不入库）
//
//	Query: chainId（默认 1）、address（可选）、topic0/1/2（可选 0x hash）、
//	       dedupField（可选 "" / topic1 / topic2 / address / txHash / blockNumber）、
//	       startBlock（可选）、endBlock（可选）
func (c *BeholderController) getEvents(ctx *gin.Context) {
	chainId, err := strconv.Atoi(ctx.DefaultQuery("chainId", "1"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "chainId 参数无效"})
		return
	}
	address := ctx.Query("address")
	topic0 := ctx.Query("topic0")
	topic1 := ctx.Query("topic1")
	topic2 := ctx.Query("topic2")
	dedupField := ctx.Query("dedupField")
	// persist 开关：前端 checkbox 上传 "true"/"1" 视为开启
	persist := false
	if pv := ctx.DefaultQuery("persist", "false"); pv == "true" || pv == "1" {
		persist = true
	}

	var startBlock, endBlock uint64
	if sb := ctx.Query("startBlock"); sb != "" {
		if startBlock, err = strconv.ParseUint(sb, 10, 64); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "startBlock 参数无效"})
			return
		}
	}
	if eb := ctx.Query("endBlock"); eb != "" {
		if endBlock, err = strconv.ParseUint(eb, 10, 64); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "endBlock 参数无效"})
			return
		}
	}

	results, scannedStart, scannedEnd, err := c.eventInstant.GetEvents(ctx.Request.Context(), chainId, address, topic0, topic1, topic2, dedupField, startBlock, endBlock, persist)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{
		"chainId":      chainId,
		"address":      address,
		"topic0":       topic0,
		"topic1":       topic1,
		"topic2":       topic2,
		"dedupField":   dedupField,
		"persist":      persist,
		"count":        len(results),
		"scannedStart": scannedStart,
		"scannedEnd":   scannedEnd,
		"content":      results,
	})
}

// getTempEvents 查询临时表 event_query_temp，支持按 status 筛选。
//
//	Query: chainId（可选，缺省不过滤链）、
//	       status（可选：数字=精确匹配；"null"=status IS NULL；缺省=不过滤）
//
// 注意 status 不用 DefaultQuery 给默认值——缺省必须语义为"不过滤"，
// 不能误当成某个具体状态。
func (c *BeholderController) getTempEvents(ctx *gin.Context) {
	chainId := 0
	if cv := strings.TrimSpace(ctx.Query("chainId")); cv != "" {
		v, err := strconv.Atoi(cv)
		if err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "chainId 参数无效"})
			return
		}
		chainId = v
	}

	var statusPtr *int
	statusIsNull := false
	if sv := strings.TrimSpace(ctx.Query("status")); sv != "" {
		if strings.EqualFold(sv, "null") {
			statusIsNull = true
		} else {
			v, err := strconv.Atoi(sv)
			if err != nil {
				ctx.JSON(http.StatusBadRequest, gin.H{"error": "status 参数无效（支持数字或 null）"})
				return
			}
			statusPtr = &v
		}
	}

	results, err := c.eventInstant.ListTemp(chainId, statusPtr, statusIsNull)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	statusFilter := "全部"
	switch {
	case statusIsNull:
		statusFilter = "NULL"
	case statusPtr != nil:
		statusFilter = strconv.Itoa(*statusPtr)
	}

	ctx.JSON(http.StatusOK, gin.H{
		"chainId":      chainId,
		"statusFilter": statusFilter,
		"count":        len(results),
		"content":      results,
	})
}

// postTxVerify 触发交易核验：逐条查临时表中的 tx，按配置比较两侧地址并回写 status。
//
//	Body: TxVerifyConfig（chainId 必填，其余字段可选——缺省取 service 默认：
//	      txField=from, eventField=topic1, matchStatus=0, mismatchStatus=1,
//	      onlyNull=true, maxWorkers=18）
func (c *BeholderController) postTxVerify(ctx *gin.Context) {
	var cfg instantcommon.TxVerifyConfig
	if err := ctx.ShouldBindJSON(&cfg); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效: " + err.Error()})
		return
	}
	if cfg.ChainID == 0 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "chainId 必填"})
		return
	}

	result, err := c.txVerifyInstant.VerifyTransactions(ctx.Request.Context(), cfg)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, gin.H{
		"chainId": cfg.ChainID,
		"result":  result,
	})
}

// getPairsTasksPaged 获取交易对任务列表
func (c *BeholderController) getPairsTasksPaged(ctx *gin.Context) {
	// 解析请求参数
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "20"))
	status, _ := strconv.Atoi(ctx.DefaultQuery("status", "-100"))
	sortBy := ctx.DefaultQuery("sortBy", "startTime")
	direction := ctx.DefaultQuery("direction", "desc")

	// 构建分页查询
	offset := page * size

	var tasks []burnpair.BurnPairTask
	var total int64

	// 映射前端字段名到数据库列名
	sortField := sortBy
	switch sortBy {
	case "startTime":
		sortField = "start_time"
	case "endTime":
		sortField = "end_time"
	}

	// 根据状态查询任务
	query := c.db.Model(&burnpair.BurnPairTask{})

	if status != -100 {
		query = query.Where("status = ?", status)
	}

	// 计算总数
	query.Count(&total)

	// 执行分页查询
	if direction == "desc" {
		query = query.Order(sortField + " DESC")
	} else {
		query = query.Order(sortField + " ASC")
	}

	err := query.Offset(offset).Limit(size).Find(&tasks).Error
	if err != nil {
		return
	}

	// 构建响应
	response := gin.H{
		"content":          tasks,
		"totalElements":    total,
		"totalPages":       (total + int64(size) - 1) / int64(size),
		"number":           page,
		"size":             size,
		"first":            page == 0,
		"last":             (page+1)*size >= int(total),
		"numberOfElements": len(tasks),
		"empty":            len(tasks) == 0,
	}

	ctx.JSON(http.StatusOK, response)
}

// getPairsPaged 获取交易对分页列表
func (c *BeholderController) getPairsPaged(ctx *gin.Context) {
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "200"))
	checkState, _ := strconv.Atoi(ctx.DefaultQuery("checkState", "-1"))
	sortBy := ctx.DefaultQuery("sortBy", "valueInUsd")
	direction := ctx.DefaultQuery("direction", "desc")

	offset := page * size

	var pairs []burnpair.UniswapPair
	var total int64

	sortField := utils.ToSnake(sortBy)

	query := c.db.Model(&burnpair.UniswapPair{}).Where("code_got = ? AND deleted = ?", 1, 0)

	if checkState != -1 {
		query = query.Where("check_state = ?", checkState)
	}

	query.Count(&total)

	if direction == "desc" {
		query = query.Order(sortField + " DESC")
	} else {
		query = query.Order(sortField + " ASC")
	}

	err := query.Debug().Offset(offset).Limit(size).Find(&pairs).Error
	if err != nil {
		return
	}

	response := gin.H{
		"content":          pairs,
		"totalElements":    total,
		"totalPages":       (total + int64(size) - 1) / int64(size),
		"number":           page,
		"size":             size,
		"first":            page == 0,
		"last":             (page+1)*size >= int(total),
		"numberOfElements": len(pairs),
		"empty":            len(pairs) == 0,
	}

	ctx.JSON(http.StatusOK, response)
}

// getSendersPaged 获取发送者分页列表
func (c *BeholderController) getSendersPaged(ctx *gin.Context) {
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "200"))
	status, _ := strconv.Atoi(ctx.DefaultQuery("status", "-1"))
	chainId, _ := strconv.Atoi(ctx.DefaultQuery("chainId", "1"))
	callbackKey := ctx.DefaultQuery("callbackKey", "")

	offset := page * size

	var senders []uniswapcallback.ThreeSender
	var total int64

	query := c.db.Model(&uniswapcallback.ThreeSender{}).Where("code_got > ? AND chain_id = ?", 1, chainId)

	if callbackKey != "" {
		query = query.Where("callback_key = ?", callbackKey)
	}

	if status != -1 {
		query = query.Where("status = ?", status)
	}

	query.Count(&total)

	err := query.Offset(offset).Limit(size).Find(&senders).Error
	if err != nil {
		return
	}

	response := gin.H{
		"content":          senders,
		"totalElements":    total,
		"totalPages":       (total + int64(size) - 1) / int64(size),
		"number":           page,
		"size":             size,
		"first":            page == 0,
		"last":             (page+1)*size >= int(total),
		"numberOfElements": len(senders),
		"empty":            len(senders) == 0,
	}

	ctx.JSON(http.StatusOK, response)
}

// getSendersTasksPaged 获取发送者任务列表
func (c *BeholderController) getSendersTasksPaged(ctx *gin.Context) {
	// 解析请求参数
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "20"))
	status, _ := strconv.Atoi(ctx.DefaultQuery("status", "-100"))
	chainId, _ := strconv.Atoi(ctx.DefaultQuery("chainId", "1"))
	callbackKey := ctx.DefaultQuery("callbackKey", "")
	sortBy := ctx.DefaultQuery("sortBy", "startTime")
	direction := ctx.DefaultQuery("direction", "desc")

	// 构建分页查询
	offset := page * size

	var tasks []uniswapcallback.SwapCallbackTask
	var total int64

	// 映射前端字段名到数据库列名
	sortField := sortBy
	switch sortBy {
	case "startTime":
		sortField = "start_time"
	case "endTime":
		sortField = "end_time"
	}

	// 根据状态和链 ID 查询任务
	query := c.db.Model(&uniswapcallback.SwapCallbackTask{}).Where("chain_id = ?", chainId)

	if callbackKey != "" {
		query = query.Where("callback_key = ?", callbackKey)
	}

	if status != -100 {
		query = query.Where("status = ?", status)
	}

	// 计算总数
	query.Count(&total)

	// 执行分页查询
	if direction == "desc" {
		query = query.Order(sortField + " DESC")
	} else {
		query = query.Order(sortField + " ASC")
	}

	err := query.Offset(offset).Limit(size).Find(&tasks).Error
	if err != nil {
		return
	}

	// 构建响应
	response := gin.H{
		"content":          tasks,
		"totalElements":    total,
		"totalPages":       (total + int64(size) - 1) / int64(size),
		"number":           page,
		"size":             size,
		"first":            page == 0,
		"last":             (page+1)*size >= int(total),
		"numberOfElements": len(tasks),
		"empty":            len(tasks) == 0,
	}

	ctx.JSON(http.StatusOK, response)
}

// pairSyncBurnRow v_pair_sync_burn 视图行（pair 创建 ↔ 最新 Sync ↔ 该 pair 发起的外部销毁）
// 视图列名：chain_id, factory, token0, token1, createdBlock, address（pair 地址）,
// syncBlock, syncCount, syncHash, burnHash, burnCount, reserve0, reserve1
// LEFT JOIN input 表（键：chain_id + address=pair 地址）带出 status/input，可能为 NULL。
// LEFT JOIN token_alias 两次带出 alias 与 decimals，用于前端计算 reserve / 10^decimals。
// Reserve0 对应 token0 的储备，Reserve1 对应 token1 的储备。
type pairSyncBurnRow struct {
	ChainID      int     `json:"chainId"      gorm:"column:chain_id"`
	Factory      string  `json:"factory"      gorm:"column:factory"`
	Token0       string  `json:"token0"       gorm:"column:token0"`
	Token1       string  `json:"token1"       gorm:"column:token1"`
	CreatedBlock uint64  `json:"createdBlock" gorm:"column:createdBlock"`
	PairAddress  string  `json:"pairAddress"  gorm:"column:address"`
	SyncBlock    uint64  `json:"syncBlock"    gorm:"column:syncBlock"`
	SyncCount    int     `json:"syncCount"    gorm:"column:syncCount"`
	SyncHash     string  `json:"syncHash"     gorm:"column:syncHash"`
	BurnHash     string  `json:"burnHash"     gorm:"column:burnHash"`
	BurnCount    int     `json:"burnCount"    gorm:"column:burnCount"`
	Status       *int    `json:"status"       gorm:"column:status"`
	Input        *string `json:"input"       gorm:"column:input"`
	// token0/token1 在 token_alias 表中命中时的别名与精度（LEFT JOIN，未命中为 null）
	Token0Alias   *string `json:"token0Alias"   gorm:"column:token0_alias"`
	Token1Alias   *string `json:"token1Alias"   gorm:"column:token1_alias"`
	Token0Decimal *int    `json:"token0Decimal" gorm:"column:token0_decimal"`
	Token1Decimal *int    `json:"token1Decimal" gorm:"column:token1_decimal"`
	// reserve0/reserve1 来自 v_pair（sync_event 的储备），varchar(78) 存大整数字符串
	Reserve0 *string `json:"reserve0" gorm:"column:reserve0"`
	Reserve1 *string `json:"reserve1" gorm:"column:reserve1"`
}

// getPairSyncBurnPaged 分页查询 v_pair_sync_burn 视图（pair ↔ sync ↔ 外部销毁）
//
//	Query: chainId（默认 2=BSC）、page（默认 0）、size（默认 100）、
//	       sortBy（默认 createdBlock，可选 syncBlock/syncCount/burnCount，均倒序）
func (c *BeholderController) getPairSyncBurnPaged(ctx *gin.Context) {
	chainId, _ := strconv.Atoi(ctx.DefaultQuery("chainId", "2"))
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "100"))
	if size <= 0 || size > 1000 {
		size = 100
	}
	if page < 0 {
		page = 0
	}

	sortWhitelist := map[string]string{
		"createdBlock": "createdBlock",
		"syncBlock":    "syncBlock",
		"syncCount":    "syncCount",
		"burnCount":    "burnCount",
	}
	sortBy := ctx.DefaultQuery("sortBy", "createdBlock")
	sortField, ok := sortWhitelist[sortBy]
	if !ok {
		sortField = "createdBlock"
	}

	offset := page * size

	var rows []pairSyncBurnRow
	var total int64

	// LEFT JOIN input：status/input 按 (chain_id, address=pair 地址) 关联，无记录时为 NULL
	// LEFT JOIN token_alias 两次：token0/token1 命中别名表时带出 alias
	countQ := c.db.Table("v_pair_sync_burn v").
		Joins("LEFT JOIN input i ON i.chain_id = v.chain_id AND i.address = v.address").
		Joins("LEFT JOIN token_alias ta0 ON ta0.chain_id = v.chain_id AND ta0.address = v.token0").
		Joins("LEFT JOIN token_alias ta1 ON ta1.chain_id = v.chain_id AND ta1.address = v.token1").
		Where("v.chain_id = ?", chainId)
	countQ.Count(&total)

	err := c.db.Table("v_pair_sync_burn v").
		Select("v.*, i.status AS status, i.input AS input, ta0.alias AS token0_alias, ta1.alias AS token1_alias, ta0.decimals AS token0_decimal, ta1.decimals AS token1_decimal").
		Joins("LEFT JOIN input i ON i.chain_id = v.chain_id AND i.address = v.address").
		Joins("LEFT JOIN token_alias ta0 ON ta0.chain_id = v.chain_id AND ta0.address = v.token0").
		Joins("LEFT JOIN token_alias ta1 ON ta1.chain_id = v.chain_id AND ta1.address = v.token1").
		Where("v.chain_id = ?", chainId).
		Order("v." + sortField + " DESC").
		Offset(offset).Limit(size).
		Find(&rows).Error
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	response := gin.H{
		"content":          rows,
		"totalElements":    total,
		"totalPages":       (total + int64(size) - 1) / int64(size),
		"number":           page,
		"size":             size,
		"first":            page == 0,
		"last":             (page+1)*size >= int(total),
		"numberOfElements": len(rows),
		"empty":            len(rows) == 0,
	}
	ctx.JSON(http.StatusOK, response)
}

// updatePairSyncBurnInput 编辑 pair 的 status/input（upsert 到 input 表）
//
// Body: {"chainId": 2, "address": "0x..", "status": 1, "input": "0x..."}
// status/input 可缺省（status→0，input→""）；键 (chain_id, address) 冲突时覆盖。
func (c *BeholderController) updatePairSyncBurnInput(ctx *gin.Context) {
	var req struct {
		ChainId int     `json:"chainId"`
		Address string  `json:"address"`
		Status  *int    `json:"status"`
		Input   *string `json:"input"`
	}
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.Address == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "address is required"})
		return
	}

	status := 0
	if req.Status != nil {
		status = *req.Status
	}
	input := ""
	if req.Input != nil {
		input = *req.Input
	}

	err := c.db.Exec(
		"INSERT INTO input (chain_id, address, status, input) VALUES (?, ?, ?, ?) "+
			"ON DUPLICATE KEY UPDATE status = VALUES(status), input = VALUES(input)",
		req.ChainId, req.Address, status, input).Error
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"success": true})
}

// listFunctionCalls 列出所有 function_call 监控行
func (c *BeholderController) listFunctionCalls(ctx *gin.Context) {
	var rows []modelwl.FunctionCall
	if err := c.db.Order("chain_id ASC, address ASC, function_name ASC").Find(&rows).Error; err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"content": rows, "total": len(rows)})
}

// refreshFunctionCalls 触发 watchlist 服务逐条 eth_call，刷新 lastValue/lastBlock
func (c *BeholderController) refreshFunctionCalls(ctx *gin.Context) {
	results, err := c.watchlistSvc.Refresh(ctx.Request.Context())
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"results": results, "total": len(results)})
}

// getCodeByToken 根据token_address查询Code
func (c *BeholderController) getCodeByToken(ctx *gin.Context) {
	tokenAddress := ctx.Param("tokenAddress")
	chainIdStr := ctx.DefaultQuery("chainId", "1")
	chainId, err := strconv.Atoi(chainIdStr)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "无效的 chainId"})
		return
	}

	var code model.ContractCode
	err = c.db.Where("address = ? AND chain_id = ?", tokenAddress, chainId).First(&code).Error
	if err != nil {
		ctx.Status(http.StatusNotFound)
		return
	}

	ctx.JSON(http.StatusOK, code)
}

// getVerifiedCode 仅获取指定地址的已验证源代码（命中 contract_code 时直接返回，否则请求 Etherscan 并落库）
//
//	Query: address（必填，0x+40hex）、chainId（默认 1）
//	返回: {"address","chainId","status":"verified|unverified|failed","code","filename","message"}
func (c *BeholderController) getVerifiedCode(ctx *gin.Context) {
	address := strings.TrimSpace(ctx.Query("address"))
	if len(address) != 42 || !strings.HasPrefix(strings.ToLower(address), "0x") {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "address 参数无效"})
		return
	}
	chainId, err := strconv.Atoi(ctx.DefaultQuery("chainId", "1"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "chainId 参数无效"})
		return
	}

	result := c.getCodeService.GetVerifiedCode(address, chainId)
	ctx.JSON(http.StatusOK, result)
}

// sendPairsTask 发送交易对任务到RabbitMQ
func (c *BeholderController) sendPairsTask(ctx *gin.Context) {
	taskId, err := strconv.Atoi(ctx.Param("taskId"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("无效的任务ID: %s", ctx.Param("taskId"))})
		return
	}

	err = c.publisher.SendTaskMessage(taskId)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{"message": fmt.Sprintf("任务 %d 发送成功", taskId)})
}

// updateSenderStatus 修改发送者状态
func (c *BeholderController) updateSenderStatus(ctx *gin.Context) {
	address := ctx.Param("address")
	status, err := strconv.Atoi(ctx.Query("status"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "status参数无效"})
		return
	}
	chainId, _ := strconv.Atoi(ctx.DefaultQuery("chainId", "1"))
	callbackKey := ctx.DefaultQuery("callbackKey", "")

	var sender uniswapcallback.ThreeSender
	query := c.db.Where("address = ? AND chain_id = ?", address, chainId)
	if callbackKey != "" {
		query = query.Where("callback_key = ?", callbackKey)
	}
	result := query.First(&sender)
	if result.Error != nil {
		ctx.Status(http.StatusNotFound)
		return
	}

	sender.Status = status
	c.db.Save(&sender)

	ctx.Status(http.StatusOK)
}

// sendSendersTask 发送发送者任务到RabbitMQ
func (c *BeholderController) sendSendersTask(ctx *gin.Context) {
	taskId, err := strconv.Atoi(ctx.Param("taskId"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("无效的任务ID: %s", ctx.Param("taskId"))})
		return
	}

	params := make(map[string]interface{})
	for k, v := range ctx.Request.URL.Query() {
		if len(v) > 0 {
			params[k] = v[0]
		}
	}

	err = c.publisher.SendTaskMessageWithParams(taskId, params)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{"message": fmt.Sprintf("任务 %d 发送成功", taskId)})
}

// getBurnsPaged 分页查询 burn_event 表
// GET /api/burns/paged?chainId=2&page=0&size=100&sortBy=repeatCount
func (c *BeholderController) getBurnsPaged(ctx *gin.Context) {
	chainId, _ := strconv.Atoi(ctx.DefaultQuery("chainId", "2"))
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "100"))
	sortBy := ctx.DefaultQuery("sortBy", "repeatCount")

	if size <= 0 || size > 1000 {
		size = 100
	}
	if page < 0 {
		page = 0
	}

	validSort := map[string]string{
		"repeatCount": "repeat_count DESC",
		"fromAddr":    "from_addr ASC",
		"txHash":      "tx_hash DESC",
	}
	orderClause, ok := validSort[sortBy]
	if !ok {
		orderClause = "repeat_count DESC"
	}

	var total int
	c.db.Table("burn_event").Where("chain_id = ?", chainId).Count(&total)

	var rows []modelcommon.BurnEvent
	c.db.Where("chain_id = ?", chainId).
		Order(orderClause).
		Offset(page * size).Limit(size).
		Find(&rows)

	ctx.JSON(http.StatusOK, gin.H{
		"content": rows,
		"total":   total,
		"page":    page,
		"size":    size,
		"chainId": chainId,
	})
}

// getSolidaryBurnCrossPaged 分页查询 solidary_sync_event × burn_event_old 交集
// GET /api/solidary-burn-cross/paged?chainId=2&page=0&size=100&sortBy=syncRepeatCount
// Join: solidary_sync_event s INNER JOIN burn_event_old o
//
//	ON s.chain_id = o.chain_id AND s.address = o.from_addr
//
// 返回两边字段：chainId/address/syncTxHash/syncRepeatCount/burnTxHash/burnRepeatCount
func (c *BeholderController) getSolidaryBurnCrossPaged(ctx *gin.Context) {
	chainId, _ := strconv.Atoi(ctx.DefaultQuery("chainId", "2"))
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "100"))
	sortBy := ctx.DefaultQuery("sortBy", "syncRepeatCount")

	if size <= 0 || size > 1000 {
		size = 100
	}
	if page < 0 {
		page = 0
	}

	// 排序白名单（防注入）；别名映射到原始列
	validSort := map[string]string{
		"syncRepeatCount": "s.repeat_count DESC",
		"burnRepeatCount": "o.repeat_count DESC",
		"address":         "s.address ASC",
	}
	orderClause, ok := validSort[sortBy]
	if !ok {
		orderClause = "s.repeat_count DESC"
	}

	// 内连接查询（原始 SQL，避免 GORM 在跨表无模型时拼接复杂）
	// LEFT JOIN input 表（键：chain_id + address=pair 地址）带出 status/input，可能为 NULL
	selectSQL := `
		SELECT
			s.chain_id        AS chain_id,
			s.address         AS address,
			s.tx_hash         AS sync_tx_hash,
			s.repeat_count    AS sync_repeat_count,
			o.tx_hash         AS burn_tx_hash,
			o.repeat_count    AS burn_repeat_count,
			i.status          AS status,
			i.input           AS input
		FROM solidary_sync_event s
		INNER JOIN burn_event_old o
		  ON s.chain_id = o.chain_id AND s.address = o.from_addr
		LEFT JOIN input i
		  ON i.chain_id = s.chain_id AND i.address = s.address
		WHERE s.chain_id = ?
		ORDER BY ` + orderClause + `
		LIMIT ? OFFSET ?`

	type crossRow struct {
		ChainID         int     `gorm:"column:chain_id" json:"chainId"`
		Address         string  `gorm:"column:address" json:"address"`
		SyncTxHash      string  `gorm:"column:sync_tx_hash" json:"syncTxHash"`
		SyncRepeatCount int     `gorm:"column:sync_repeat_count" json:"syncRepeatCount"`
		BurnTxHash      string  `gorm:"column:burn_tx_hash" json:"burnTxHash"`
		BurnRepeatCount int     `gorm:"column:burn_repeat_count" json:"burnRepeatCount"`
		Status          *int    `gorm:"column:status" json:"status"`
		Input           *string `gorm:"column:input" json:"input"`
	}

	var rows []crossRow
	if err := c.db.Raw(selectSQL, chainId, size, page*size).Scan(&rows).Error; err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// 统计总数
	countSQL := `
		SELECT COUNT(*)
		FROM solidary_sync_event s
		INNER JOIN burn_event_old o
		  ON s.chain_id = o.chain_id AND s.address = o.from_addr
		LEFT JOIN input i
		  ON i.chain_id = s.chain_id AND i.address = s.address
		WHERE s.chain_id = ?`
	var total int
	c.db.Raw(countSQL, chainId).Count(&total)

	ctx.JSON(http.StatusOK, gin.H{
		"content": rows,
		"total":   total,
		"page":    page,
		"size":    size,
		"chainId": chainId,
	})
}

// formatReserveForDisplay 把 *big.Int 的十进制字符串（uint112 reserve）除以 1e18，
// 用科学计数法（尾数 4 位小数）返回展示串。空值/解析失败返回空串。用 big.Float 256 位
// 精度避免 uint112（最多 34 位十进制）在 float64 下丢精度。
func formatReserveForDisplay(raw *string) string {
	if raw == nil || *raw == "" {
		return ""
	}
	v, ok := new(big.Int).SetString(*raw, 10)
	if !ok {
		return ""
	}
	f := new(big.Float).SetPrec(256).SetInt(v)
	div := new(big.Float).SetPrec(256).SetInt(big.NewInt(1000000000000000000))
	f.Quo(f, div)
	return f.Text('e', 1)
}

// getSolidaryPairCreatedPaged solidary_sync_event × pair_created_event 交集查询（分页）
// GET /api/solidary-pair-created/paged?chainId=2&page=0&size=100&sortBy=syncBlock
// Join: solidary_sync_event s INNER JOIN pair_created_event p
//
//	ON s.chain_id = p.chain_id AND s.address = p.pair_address
//
// 返回两边字段：chainId/address/syncTxHash/syncBlock/syncRepeatCount/token0/token1/createdBlock
// LEFT JOIN input i（键：chain_id + address=pair 地址）带出 status/input，可能为 NULL
// LEFT JOIN token_alias 两次：token0/token1 命中别名表时带出 alias（前端展示用 badge 替代完整地址）
func (c *BeholderController) getSolidaryPairCreatedPaged(ctx *gin.Context) {
	chainId, _ := strconv.Atoi(ctx.DefaultQuery("chainId", "2"))
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "100"))
	sortBy := ctx.DefaultQuery("sortBy", "syncBlock")

	// diff 筛选（可选）：仅当请求带合法 minDiff 时才加条件，否则不过滤（返回全部）
	baseArgs := []interface{}{chainId}
	diffFilter := ""
	if v, err := strconv.ParseInt(ctx.Query("minDiff"), 10, 64); err == nil {
		// block_number 是 BIGINT UNSIGNED，直接相减在 syncBlock < createdBlock 时下溢触发 1690；
		// CAST 成 SIGNED 再减（现实块号远小于 2^63，CAST 安全）
		diffFilter = " AND (CAST(s.block_number AS SIGNED) - CAST(p.block_number AS SIGNED)) > ?"
		baseArgs = append(baseArgs, v)
	}

	// 价值筛选（可选）：勾选时仅保留 token0 或 token1 有 alias、且该侧储备价值 > 阈值的行。
	// 储备价值 = (reserve / 10^decimals) * usdt_value；reserve 在库中是原始 uint112 串，
	// 需 CAST 成 DECIMAL 并除以代币精度（取自 alias 表 decimals）。
	valueFilter := ""
	if v, err := strconv.ParseFloat(ctx.Query("minUsdt"), 64); err == nil {
		valueFilter = ` AND (
			(ta0.address IS NOT NULL AND ta0.usdt_value > 0
				AND (COALESCE(CAST(s.reserve0 AS DECIMAL(65,0)),0) / POW(10, ta0.decimals)) * ta0.usdt_value > ?)
			OR
			(ta1.address IS NOT NULL AND ta1.usdt_value > 0
				AND (COALESCE(CAST(s.reserve1 AS DECIMAL(65,0)),0) / POW(10, ta1.decimals)) * ta1.usdt_value > ?)
		)`
		baseArgs = append(baseArgs, v, v)
	}

	// status 筛选（可选）：留空不过滤；数字精确匹配 i.status；null/空/nil/none 表示未查验（i.status IS NULL）
	statusFilter := ""
	if sf := strings.TrimSpace(ctx.Query("status")); sf != "" {
		switch strings.ToLower(sf) {
		case "null", "空", "none", "nil":
			statusFilter = " AND i.status IS NULL"
		default:
			if v, err := strconv.Atoi(sf); err == nil {
				statusFilter = " AND i.status = ?"
				baseArgs = append(baseArgs, v)
			}
		}
	}

	if size <= 0 || size > 1000 {
		size = 100
	}
	if page < 0 {
		page = 0
	}

	// 排序白名单（防注入）；别名映射到原始列
	validSort := map[string]string{
		"syncBlock":       "s.block_number DESC",
		"syncRepeatCount": "s.repeat_count DESC",
		"address":         "s.address ASC",
		"createdBlock":    "p.block_number DESC",
	}
	orderClause, ok := validSort[sortBy]
	if !ok {
		orderClause = "s.block_number DESC"
	}

	// 内连接查询（原始 SQL，避免 GORM 在跨表无模型时拼接复杂）
	selectSQL := `
		SELECT
			s.chain_id     AS chain_id,
			s.address      AS address,
			s.tx_hash      AS sync_tx_hash,
			s.block_number AS sync_block_number,
			s.repeat_count AS sync_repeat_count,
			s.reserve0     AS reserve0,
			s.reserve1     AS reserve1,
			p.token0       AS token0,
			p.token1       AS token1,
			p.block_number AS created_block,
			i.status       AS status,
			i.input        AS input,
			ta0.alias      AS token0_alias,
			ta1.alias      AS token1_alias,
			GREATEST(
				COALESCE(CASE WHEN ta0.address IS NOT NULL AND ta0.usdt_value > 0
				     THEN (COALESCE(CAST(s.reserve0 AS DECIMAL(65,0)),0) / POW(10, ta0.decimals)) * ta0.usdt_value END, 0),
				COALESCE(CASE WHEN ta1.address IS NOT NULL AND ta1.usdt_value > 0
				     THEN (COALESCE(CAST(s.reserve1 AS DECIMAL(65,0)),0) / POW(10, ta1.decimals)) * ta1.usdt_value END, 0)
			) AS usd_value
		FROM solidary_sync_event s
		INNER JOIN pair_created_event p
		  ON p.chain_id = s.chain_id AND p.pair_address = s.address
		LEFT JOIN input i
		  ON i.chain_id = s.chain_id AND i.address = s.address
		LEFT JOIN token_alias ta0
		  ON ta0.chain_id = s.chain_id AND ta0.address = p.token0
		LEFT JOIN token_alias ta1
		  ON ta1.chain_id = s.chain_id AND ta1.address = p.token1
		WHERE s.chain_id = ?` + diffFilter + valueFilter + statusFilter + `
		ORDER BY ` + orderClause + `
		LIMIT ? OFFSET ?`

	type crossRow struct {
		ChainID         int     `gorm:"column:chain_id" json:"chainId"`
		Address         string  `gorm:"column:address" json:"address"`
		SyncTxHash      string  `gorm:"column:sync_tx_hash" json:"syncTxHash"`
		SyncBlock       uint64  `gorm:"column:sync_block_number" json:"syncBlock"`
		SyncRepeatCount int     `gorm:"column:sync_repeat_count" json:"syncRepeatCount"`
		Reserve0        *string `gorm:"column:reserve0" json:"reserve0"`
		Reserve1        *string `gorm:"column:reserve1" json:"reserve1"`
		Reserve0Display string  `gorm:"-" json:"reserve0Display"`
		Reserve1Display string  `gorm:"-" json:"reserve1Display"`
		Token0          string  `gorm:"column:token0" json:"token0"`
		Token1          string  `gorm:"column:token1" json:"token1"`
		CreatedBlock    uint64  `gorm:"column:created_block" json:"createdBlock"`
		Diff            int64   `gorm:"-" json:"diff"`
		Status          *int    `gorm:"column:status" json:"status"`
		Input           *string `gorm:"column:input" json:"input"`
		// token0/token1 在 token_alias 表中命中时的别名（LEFT JOIN，未命中为 null）
		Token0Alias *string `gorm:"column:token0_alias" json:"token0Alias"`
		Token1Alias *string `gorm:"column:token1_alias" json:"token1Alias"`
		// 该行储备价值（USDT）= token0/token1 两侧中较大的一侧；两侧都无 alias 时为 0
		UsdValue *float64 `gorm:"column:usd_value" json:"usdValue"`
	}

	var rows []crossRow
	selectArgs := append(append([]interface{}{}, baseArgs...), size, page*size)
	if err := c.db.Raw(selectSQL, selectArgs...).Scan(&rows).Error; err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for i := range rows {
		rows[i].Reserve0Display = formatReserveForDisplay(rows[i].Reserve0)
		rows[i].Reserve1Display = formatReserveForDisplay(rows[i].Reserve1)
		rows[i].Diff = int64(rows[i].SyncBlock) - int64(rows[i].CreatedBlock)
	}

	// 统计总数
	countSQL := `
		SELECT COUNT(*)
		FROM solidary_sync_event s
		INNER JOIN pair_created_event p
		  ON p.chain_id = s.chain_id AND p.pair_address = s.address
		LEFT JOIN input i
		  ON i.chain_id = s.chain_id AND i.address = s.address
		LEFT JOIN token_alias ta0
		  ON ta0.chain_id = s.chain_id AND ta0.address = p.token0
		LEFT JOIN token_alias ta1
		  ON ta1.chain_id = s.chain_id AND ta1.address = p.token1
		WHERE s.chain_id = ?` + diffFilter + valueFilter + statusFilter
	var total int
	c.db.Raw(countSQL, baseArgs...).Count(&total)

	ctx.JSON(http.StatusOK, gin.H{
		"content": rows,
		"total":   total,
		"page":    page,
		"size":    size,
		"chainId": chainId,
	})
}

// getSolidarySyncsPaged 分页查询 solidary_sync_event 表
// GET /api/solidary-syncs/paged?chainId=2&page=0&size=100&sortBy=repeatCount
func (c *BeholderController) getSolidarySyncsPaged(ctx *gin.Context) {
	chainId, _ := strconv.Atoi(ctx.DefaultQuery("chainId", "2"))
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "100"))
	sortBy := ctx.DefaultQuery("sortBy", "repeatCount")

	if size <= 0 || size > 1000 {
		size = 100
	}
	if page < 0 {
		page = 0
	}

	// 排序白名单（防注入）；JOIN input 后列名需带表别名限定
	validSort := map[string]string{
		"repeatCount": "s.repeat_count DESC",
		"address":     "s.address ASC",
		"txHash":      "s.tx_hash DESC",
	}
	orderClause, ok := validSort[sortBy]
	if !ok {
		orderClause = "s.repeat_count DESC"
	}

	var total int
	c.db.Table("solidary_sync_event").Where("chain_id = ?", chainId).Count(&total)

	// LEFT JOIN input 表（键：chain_id + address=pair 地址）带出 status/input，可能为 NULL
	selectSQL := `
		SELECT
			s.chain_id     AS chain_id,
			s.address      AS address,
			s.tx_hash      AS tx_hash,
			s.repeat_count AS repeat_count,
			i.status       AS status,
			i.input        AS input
		FROM solidary_sync_event s
		LEFT JOIN input i
		  ON i.chain_id = s.chain_id AND i.address = s.address
		WHERE s.chain_id = ?
		ORDER BY ` + orderClause + `
		LIMIT ? OFFSET ?`

	type syncRow struct {
		ChainID     int     `gorm:"column:chain_id" json:"chainId"`
		Address     string  `gorm:"column:address" json:"address"`
		TxHash      string  `gorm:"column:tx_hash" json:"txHash"`
		RepeatCount int     `gorm:"column:repeat_count" json:"repeatCount"`
		Status      *int    `gorm:"column:status" json:"status"`
		Input       *string `gorm:"column:input" json:"input"`
	}

	var rows []syncRow
	c.db.Raw(selectSQL, chainId, size, page*size).Scan(&rows)

	ctx.JSON(http.StatusOK, gin.H{
		"content": rows,
		"total":   total,
		"page":    page,
		"size":    size,
		"chainId": chainId,
	})
}

// getSolidaryMintsPaged 分页查询 solidary_mint_event 表
// GET /api/solidary-mints/paged?chainId=2&page=0&size=100&sortBy=repeatCount
// contract_address = 发出 mint 形态 Transfer 的合约（被 mint 的 token；LP mint 形态已在收集阶段排除）。
// LEFT JOIN input 表（键：chain_id + address=contract_address）带出 status/input，可能为 NULL。
func (c *BeholderController) getSolidaryMintsPaged(ctx *gin.Context) {
	chainId, _ := strconv.Atoi(ctx.DefaultQuery("chainId", "2"))
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "0"))
	size, _ := strconv.Atoi(ctx.DefaultQuery("size", "100"))
	sortBy := ctx.DefaultQuery("sortBy", "repeatCount")

	if size <= 0 || size > 1000 {
		size = 100
	}
	if page < 0 {
		page = 0
	}

	// 排序白名单（防注入）；JOIN input 后列名需带表别名限定
	validSort := map[string]string{
		"repeatCount":     "s.repeat_count DESC",
		"contractAddress": "s.contract_address ASC",
		"txHash":          "s.tx_hash DESC",
	}
	orderClause, ok := validSort[sortBy]
	if !ok {
		orderClause = "s.repeat_count DESC"
	}

	var total int
	c.db.Table("solidary_mint_event").Where("chain_id = ?", chainId).Count(&total)

	selectSQL := `
		SELECT
			s.chain_id         AS chain_id,
			s.contract_address AS contract_address,
			s.tx_hash          AS tx_hash,
			s.repeat_count     AS repeat_count,
			i.status           AS status,
			i.input            AS input
		FROM solidary_mint_event s
		LEFT JOIN input i
		  ON i.chain_id = s.chain_id AND i.address = s.contract_address
		WHERE s.chain_id = ?
		ORDER BY ` + orderClause + `
		LIMIT ? OFFSET ?`

	type mintRow struct {
		ChainID         int     `gorm:"column:chain_id" json:"chainId"`
		ContractAddress string  `gorm:"column:contract_address" json:"contractAddress"`
		TxHash          string  `gorm:"column:tx_hash" json:"txHash"`
		RepeatCount     int     `gorm:"column:repeat_count" json:"repeatCount"`
		Status          *int    `gorm:"column:status" json:"status"`
		Input           *string `gorm:"column:input" json:"input"`
	}

	var rows []mintRow
	c.db.Raw(selectSQL, chainId, size, page*size).Scan(&rows)

	ctx.JSON(http.StatusOK, gin.H{
		"content": rows,
		"total":   total,
		"page":    page,
		"size":    size,
		"chainId": chainId,
	})
}
