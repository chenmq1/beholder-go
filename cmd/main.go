package main

import (
	"context"
	"fmt"
	"log"

	"github.com/beholder-daemon/config"
	"github.com/beholder-daemon/internal/controller"
	"github.com/beholder-daemon/internal/service"
	"github.com/beholder-daemon/internal/service/getcode"
	"github.com/beholder-daemon/internal/utils"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
)

func main() {
	// 加载配置
	if err := config.LoadConfig(); err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// 初始化数据库
	_, err := config.InitDB()
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}

	// 初始化Web3j客户端
	log.Println("Initializing Web3j clients...")
	ethClients, err := config.InitWeb3j()
	if err != nil {
		log.Fatalf("Failed to initialize Web3j: %v", err)
	}
	log.Println("Web3j clients initialized successfully")

	// 构建 Web3Client 映射，供即时事件查询服务使用
	web3Clients := make(map[string]*utils.Web3Client)
	for name, client := range ethClients {
		web3Clients[name] = utils.NewWeb3Client(context.Background(), client, name)
	}

	// 初始化RabbitMQ连接
	rabbitMQConn, err := config.InitRabbitMQ()
	if err != nil {
		log.Fatalf("Failed to initialize RabbitMQ: %v", err)
	}
	defer rabbitMQConn.Close()

	// 初始化RabbitMQ消费者
	queueName := viper.GetString("rabbitmq.queue")
	if queueName == "" {
		queueName = "task.queue"
	}

	consumer, err := service.NewRabbitMQConsumer(rabbitMQConn, queueName)
	if err != nil {
		log.Fatalf("Failed to initialize RabbitMQ consumer: %v", err)
	}
	defer consumer.Close()

	// 启动消费者
	if err := consumer.Start(); err != nil {
		log.Fatalf("Failed to start RabbitMQ consumer: %v", err)
	}

	// 初始化Gin路由
	r := gin.Default()

	// 配置 CORS 中间件
	r.Use(cors.Default())

	// 初始化数据库连接
	db, _ := config.InitDB()

	// 初始化RabbitMQ发布者
	publisher, err := service.NewRabbitMQPublisher(rabbitMQConn)
	if err != nil {
		log.Fatalf("Failed to initialize RabbitMQ publisher: %v", err)
	}
	defer publisher.Close()

	// 注册控制器路由（含即时事件查询 /api/instant/*，面向前端实时调用，不入库）
	// getCodeService 供 capture 页查询 caller 地址的已验证源代码（命中则落库 contract_code）
	getCodeService := getcode.NewGetCodeService(db, config.NewChains(), ethClients)
	beholderController := controller.NewBeholderController(db, publisher, web3Clients, getCodeService)
	beholderController.RegisterRoutes(r)

	// 浏览器扩展上报（/api/extension/*，内存环形缓存，不入库）
	extensionController := controller.NewExtensionController()
	extensionController.RegisterRoutes(r)

	// 前端页面：即时 Approval 查询
	r.StaticFile("/approval", "./web/approval.html")
	// 前端页面：通用事件即时查询（按 topic/address 过滤、可选单字段去重）
	r.StaticFile("/event-query", "./web/event_query.html")
	// 前端页面：pair ↔ sync ↔ burn 视图
	r.StaticFile("/pair-sync-burn", "./web/pair_sync_burn.html")
	// 前端页面：burn_event 直接查询
	r.StaticFile("/burn-events", "./web/burn_events.html")
	// 前端页面：solidary_sync_event 直接查询
	r.StaticFile("/solidary-sync-events", "./web/solidary_sync_events.html")
	// 前端页面：solidary_mint_event 直接查询
	r.StaticFile("/solidary-mint-events", "./web/solidary_mint_events.html")
	// 前端页面：solidary_sync × burn_event_old 交集
	r.StaticFile("/solidary-burn-cross", "./web/solidary_burn_cross.html")
	// 前端页面：solidary_sync × pair_created_event 交集
	r.StaticFile("/solidary-pair-created", "./web/solidary_sync_pair_created.html")
	// 前端页面：发送事件收集任务到 MQ
	r.StaticFile("/send-event", "./web/send_event.html")
	// 前端页面：函数调用监控（watchlist）
	r.StaticFile("/watchlist", "./web/watchlist.html")
	// 前端页面：浏览器扩展捕获查看（trace 调用链深度缩进）
	r.StaticFile("/capture-view", "./web/capture_view.html")
	// 前端共享资源：全局顶部菜单脚本（各页面用 <nav data-active> + <script src="/web/nav.js">）
	r.StaticFile("/web/nav.js", "./web/nav.js")
	// 前端共享资源：链外链配置（Phalcon/Etherscan/Dedaub 的 slug 与域名，唯一来源）
	r.StaticFile("/web/chain_links.js", "./web/chain_links.js")
	// capture_view 页面的分析脚本：孤立 Sync / 用户输入调用
	r.StaticFile("/web/solidary_sync.js", "./web/solidary_sync.js")
	r.StaticFile("/web/user_input_taint.js", "./web/user_input_taint.js")
	// 列表页批量查验编排：串行捕获→分析→回写 status/input
	r.StaticFile("/web/batch_verify.js", "./web/batch_verify.js")

	// 获取服务端口
	port := viper.GetInt("app.port")
	if port == 0 {
		port = 8090
	}

	// 启动HTTP服务器
	addr := fmt.Sprintf(":%d", port)
	log.Printf("Server starting on %s", addr)
	if err := r.Run(addr); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}
