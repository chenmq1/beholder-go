package common

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jinzhu/gorm"
)

// SolidarySyncEvent 收集「孤立 Sync」事件：Sync 后面紧挨着的不是同地址的 Swap/Mint/Burn。
//
// Uniswap V2 pair 正常交易里事件成对出现：Swap→Sync、Mint→Sync、Burn→Sync。
// 本模型收集的是 Sync 后面没有紧跟着同地址 Swap/Mint/Burn 的「孤立」Sync——
// 可能是异常操作或其他非标准形态。
//
// 主 filter 一次拉取 topic0 ∈ {Swap, Sync, Mint, Burn}（无 topic1/2 筛选）。
// Swap/Mint/Burn 不入库（ShouldIgnoreLog 忽略），仅用于段内关联判定：
// ShouldCorrelateInSeg 检查 main[mainIdx+1]（紧接的下一条主日志）
// 是否同块、logIndex 恰好 +1、同 emitter 且是 Swap/Mint/Burn 之一——
// 是则排除（return false），否则保留（return true）。
//
// 字段：chainId、address（Sync 的发出地址即 pair 地址）、blockNumber、txHash、repeatCount，
// 以及 reserve0/reserve1/reserve_block_number（来自该 pair 最新一笔「任意 Sync」，含普通）。
// 去重键 = (chain_id, address)，同一 pair 保留 blockNumber 最新的一条，repeat_count 累加。
// 入库用两套独立版本列门控：tx_hash 用 block_number 门控，reserve 用 reserve_block_number 门控，
// 保证 tx 与 reserve 各自只进不退（见 PostProcess）。
type SolidarySyncEvent struct {
	ChainID            int16    `gorm:"primary_key;column:chain_id" json:"chainId"`
	Address            string   `gorm:"primary_key;column:address;type:varchar(66)" json:"address"`
	BlockNumber        uint64   `gorm:"column:block_number" json:"blockNumber"`
	TxHash             string   `gorm:"column:tx_hash;type:varchar(66)" json:"txHash"`
	RepeatCount        int      `gorm:"column:repeat_count;type:int" json:"repeatCount"`
	Reserve0           *big.Int `gorm:"column:reserve0;type:varchar(78)" json:"-"`
	Reserve1           *big.Int `gorm:"column:reserve1;type:varchar(78)" json:"-"`
	ReserveBlockNumber uint64   `gorm:"column:reserve_block_number" json:"-"`
}

// TableName 设置表名
func (SolidarySyncEvent) TableName() string {
	return "solidary_sync_event"
}

// 相关事件签名
const (
	// solidarySwapSig Uniswap V2 Swap(address indexed sender, uint,uint,uint,uint, address indexed to)
	solidarySwapSig = "0xd78ad95fa46c994b6551d0da85fc275fe613ce37657fb8d5e3d130840159d822"
	// solidarySyncSig Uniswap V2 Sync(uint112 reserve0, uint112 reserve1)
	solidarySyncSig = "0x1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1"
	// solidaryMintSig Uniswap V2 Mint(address indexed sender, uint256, uint256)
	solidaryMintSig = "0x4c209b5fc8ad50758f13e2e1088ba56a560dff690a1c6fef26394f4c03821c4f"
	// solidaryBurnSig Uniswap V2 Burn(address indexed sender, uint256, uint256, address indexed to)
	solidaryBurnSig = "0xdccd412f0b1252819cb1fd330b93224ca42612892bb3f4f789976e6d81936496"
)

// isPairEvent 返回 true 如果该日志的 topic0 是 Swap/Mint/Burn（非 Sync），
// 即需要被 ShouldIgnoreLog 忽略、仅用于关联判定的事件。
func isPairEvent(topic0 ethcommon.Hash) bool {
	return topic0 == ethcommon.HexToHash(solidarySwapSig) ||
		topic0 == ethcommon.HexToHash(solidaryMintSig) ||
		topic0 == ethcommon.HexToHash(solidaryBurnSig)
}

// ShouldIgnoreLog 主 filter 同时拉 Swap/Sync/Mint/Burn；Swap/Mint/Burn 不入库，
// 仅作关联判定。
func (SolidarySyncEvent) ShouldIgnoreLog(l *types.Log) bool {
	return len(l.Topics) > 0 && isPairEvent(l.Topics[0])
}

// ShouldCorrelateInSeg 段内关联过滤：Sync 紧接的下一条主日志（main[mainIdx+1]）
// 若同块、logIndex 恰好 +1、同 emitter 且是 Swap/Mint/Burn 之一 → 排除（return false）。
// 否则保留（return true）——即「孤立 Sync」。
func (SolidarySyncEvent) ShouldCorrelateInSeg(l *types.Log, mainIdx int, main, aux []types.Log) bool {
	if mainIdx+1 < len(main) {
		s := &main[mainIdx+1]
		// 同块、logIndex 恰好 +1、同 emitter、是 Swap/Mint/Burn → 排除
		if s.BlockNumber == l.BlockNumber &&
			s.Index == l.Index+1 &&
			s.Address == l.Address &&
			len(s.Topics) > 0 && isPairEvent(s.Topics[0]) {
			return false
		}
	}
	return true
}

// ShouldReplaceInSeg 同一区块段内去重键冲突时，保留 blockNumber 最新的事件；
// 同一区块内保留 logIndex 靠后的。
// 本服务为 forward 拉取：段内低块批先喂入，默认首见保留会得到段内最旧，
// 故必须显式用更新者替换。
func (SolidarySyncEvent) ShouldReplaceInSeg(existing *types.Log, incoming *types.Log) bool {
	if incoming.BlockNumber != existing.BlockNumber {
		return incoming.BlockNumber > existing.BlockNumber
	}
	return incoming.Index > existing.Index
}

// ShouldReplaceInMerge 跨区块段合并去重键冲突时，同样保留 blockNumber 最新的事件。
// segments 按块升序合并，默认首见保留会得到最旧段，故必须显式用更新者替换。
func (SolidarySyncEvent) ShouldReplaceInMerge(existing *types.Log, incoming *types.Log) bool {
	if incoming.BlockNumber != existing.BlockNumber {
		return incoming.BlockNumber > existing.BlockNumber
	}
	return incoming.Index > existing.Index
}

// ---- 旁路聚合（SegmentAggregator）：收集「任意 Sync」的最新 reserve ----

// solidaryReserveEntry 记录某个 pair 最新一笔任意 Sync（普通或孤立）的 reserve。
type solidaryReserveEntry struct {
	Reserve0 *big.Int
	Reserve1 *big.Int
	Block    uint64
	LogIdx   uint
}

// solidaryReserveState 按 pair 地址（小写）聚合段内/全局最新 reserve。
type solidaryReserveState map[string]*solidaryReserveEntry

// NewSegmentState 每个区块段独立状态，段内单 goroutine 使用，无需加锁。
func (SolidarySyncEvent) NewSegmentState() interface{} {
	return solidaryReserveState{}
}

// Aggregate 段内每条原始日志都调用（在 ShouldIgnoreLog/ShouldCorrelateInSeg 过滤之前）：
// 仅对 Sync 事件解码 reserve，按 (区块号, logIndex) 保留该 pair 最新一笔。
// 这样被过滤掉的普通 Sync 也能贡献 reserve。
func (SolidarySyncEvent) Aggregate(state interface{}, l *types.Log, _ int, _, _ []types.Log) {
	if len(l.Topics) == 0 || l.Topics[0] != ethcommon.HexToHash(solidarySyncSig) {
		return
	}
	r0, r1, ok := decodeReserves(l.Data)
	if !ok {
		return
	}
	st := state.(solidaryReserveState)
	addr := strings.ToLower(l.Address.Hex())
	if cur, ok := st[addr]; ok {
		if l.BlockNumber < cur.Block || (l.BlockNumber == cur.Block && l.Index <= cur.LogIdx) {
			return
		}
	}
	st[addr] = &solidaryReserveEntry{Reserve0: r0, Reserve1: r1, Block: l.BlockNumber, LogIdx: l.Index}
}

// MergeSegmentState 顺序合并段状态进全局：每个 pair 取 (区块号, logIndex) 较新者。
func (SolidarySyncEvent) MergeSegmentState(global, segment interface{}) {
	g := global.(solidaryReserveState)
	for addr, e := range segment.(solidaryReserveState) {
		if cur, ok := g[addr]; ok {
			if e.Block < cur.Block || (e.Block == cur.Block && e.LogIdx <= cur.LogIdx) {
				continue
			}
		}
		g[addr] = e
	}
}

// decodeReserves 从 Sync data 解码 (uint112 reserve0, uint112 reserve1)：
// ABI 编码为两个左填充的 32 字节大端字。
func decodeReserves(data []byte) (*big.Int, *big.Int, bool) {
	if len(data) < 64 {
		return nil, nil, false
	}
	return new(big.Int).SetBytes(data[0:32]), new(big.Int).SetBytes(data[32:64]), true
}

// ---- 自定义入库（CustomPostProcessor）：tx 与 reserve 双版本列门控 ----

const solidarySyncInsertSQL = "INSERT INTO `solidary_sync_event` " +
	"(chain_id, address, block_number, tx_hash, repeat_count, reserve0, reserve1, reserve_block_number) " +
	"VALUES (?, ?, ?, ?, ?, ?, ?, ?) " +
	"ON DUPLICATE KEY UPDATE " +
	"tx_hash = IF(VALUES(block_number) >= block_number, VALUES(tx_hash), tx_hash), " +
	"reserve0 = IF(VALUES(reserve_block_number) >= reserve_block_number, VALUES(reserve0), reserve0), " +
	"reserve1 = IF(VALUES(reserve_block_number) >= reserve_block_number, VALUES(reserve1), reserve1), " +
	"block_number = GREATEST(block_number, VALUES(block_number)), " +
	"reserve_block_number = GREATEST(reserve_block_number, VALUES(reserve_block_number)), " +
	"repeat_count = repeat_count + VALUES(repeat_count)"

// solidaryReserveUpdateSQL 仅刷新已有行的 reserve（不插入新行）：
// 用于本次只出普通 Sync、但库里已有行的 pair。reserve_block_number 门控保证只进不退。
const solidaryReserveUpdateSQL = "UPDATE `solidary_sync_event` " +
	"SET reserve0 = IF(? >= reserve_block_number, ?, reserve0), " +
	"reserve1 = IF(? >= reserve_block_number, ?, reserve1), " +
	"reserve_block_number = GREATEST(reserve_block_number, ?) " +
	"WHERE chain_id = ? AND address = ?"

// PostProcess 自定义入库，覆盖通用 insertSQL 路径。
// side 为 SegmentAggregator 合并后的全局 reserve 状态（全量 pair 的最新任意 Sync reserve）。
// 分两类写入：
//  1. 本次出了孤立事件的 pair（events 中）：完整 upsert——tx 用 block_number 门控、
//     reserve 用 reserve_block_number 门控、repeat_count 累加，必要时建新行。
//  2. 本次只出普通 Sync、但库里已有行的 pair（side 中有、events 中无）：仅刷新 reserve，
//     不建新行（表语义保持「孤立 pair 注册表」不变）。
//
// 两套门控各自独立、只进不退。
func (SolidarySyncEvent) PostProcess(db *gorm.DB, events map[string]types.Log, counts map[string]int, side interface{}, chainId int) (int, error) {
	sideMap, _ := side.(solidaryReserveState)
	if len(events) == 0 && len(sideMap) == 0 {
		return 0, nil
	}

	// 孤立事件按 address 建反查表（address -> 最新孤立 log + repeat_count）
	type isolatedRow struct {
		log    types.Log
		repeat int
	}
	isolated := make(map[string]isolatedRow, len(events))
	for key, l := range events {
		rc := 1
		if counts != nil {
			if c, ok := counts[key]; ok && c > 0 {
				rc = c
			}
		}
		isolated[strings.ToLower(l.Address.Hex())] = isolatedRow{log: l, repeat: rc}
	}

	inserted := 0
	var errs []error

	// 1) 孤立 pair：完整 upsert（tx + reserve 双门控 + repeat_count），必要时建新行
	for addr, row := range isolated {
		var r0, r1 string
		var rbn uint64
		if e, ok := sideMap[addr]; ok {
			r0, r1, rbn = e.Reserve0.String(), e.Reserve1.String(), e.Block
		} else {
			r0, r1 = "0", "0"
		}
		result := db.Exec(solidarySyncInsertSQL,
			chainId, addr, row.log.BlockNumber, strings.ToLower(row.log.TxHash.Hex()), row.repeat, r0, r1, rbn,
		)
		if result.Error != nil {
			errs = append(errs, fmt.Errorf("tx %s 入库失败: %w", row.log.TxHash.Hex(), result.Error))
			continue
		}
		if result.RowsAffected == 1 {
			inserted++
		}
	}

	// 2) 只出普通 Sync、但库里已有行的 pair：仅刷新 reserve，WHERE 命中才更新，不建新行
	for addr, e := range sideMap {
		if _, ok := isolated[addr]; ok {
			continue // 已在第 1 步处理
		}
		r0, r1, rbn := e.Reserve0.String(), e.Reserve1.String(), e.Block
		result := db.Exec(solidaryReserveUpdateSQL, rbn, r0, rbn, r1, rbn, chainId, addr)
		if result.Error != nil {
			errs = append(errs, fmt.Errorf("pair %s reserve 刷新失败: %w", addr, result.Error))
			continue
		}
	}

	return inserted, errors.Join(errs...)
}

// 建表语句：
//
// CREATE TABLE IF NOT EXISTS solidary_sync_event (
//   chain_id SMALLINT NOT NULL,
//   address VARCHAR(66) NOT NULL,
//   block_number BIGINT UNSIGNED NOT NULL DEFAULT 0,
//   tx_hash VARCHAR(66) NOT NULL,
//   repeat_count INT NOT NULL DEFAULT 0,
//   reserve0 VARCHAR(78) NULL,
//   reserve1 VARCHAR(78) NULL,
//   reserve_block_number BIGINT UNSIGNED NOT NULL DEFAULT 0,
//   PRIMARY KEY (chain_id, address)
// ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
//
// 已有表的迁移语句（block_number 已加）：
//
// ALTER TABLE solidary_sync_event
//   ADD COLUMN reserve0 VARCHAR(78) NULL,
//   ADD COLUMN reserve1 VARCHAR(78) NULL,
//   ADD COLUMN reserve_block_number BIGINT UNSIGNED NOT NULL DEFAULT 0;
