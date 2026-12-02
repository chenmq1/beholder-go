package utils

import (
	"context"

	"github.com/ethereum/go-ethereum/ethclient"
)

// Web3Client Web3客户端结构体
type Web3Client struct {
	Ctx         context.Context
	EthClient   *ethclient.Client
	NetworkName string
}

// NewWeb3Client 创建Web3Client实例
func NewWeb3Client(ctx context.Context, ethClient *ethclient.Client, networkName string) *Web3Client {
	return &Web3Client{
		Ctx:         ctx,
		EthClient:   ethClient,
		NetworkName: networkName,
	}
}

// ChainNameById 返回 chainId 对应的客户端网络名，与 InitWeb3j 注册到 map 的 key 一致。
// 找不到时返回空串。
func ChainNameById(chainId int) string {
	switch chainId {
	case 1:
		return "ethereum"
	case 2:
		return "bsc"
	case 3:
		return "polygon"
	case 4:
		return "arbitrum"
	case 5:
		return "base"
	case 6:
		return "optimism"
	}
	return ""
}
