# Transaction Benchmark Usage Guide

本文档说明如何使用 `core/tx_benchmark_test.go` 来测试**真实EVM交易**在GETH和Forerunner之间的执行耗时对比。

## 重要说明

**该benchmark文件已经修改为使用 `core/uniswap-t100-c20.json` 文件中的第一笔真实交易进行测试！**

JSON文件包含：
- 完整的预状态（账户余额、合约代码、存储等）
- 真实的Uniswap交易数据
- 区块环境信息（gas限制、时间戳等）

## 文件说明

**文件位置**: `core/tx_benchmark_test.go`

该文件提供了三种测试方式：

1. **标准Go Benchmark测试** - 使用Go的benchmark框架进行性能测试
2. **直接对比测试** - 运行多次迭代并输出详细对比结果（推荐）
3. **使用真实JSON交易数据** - 从uniswap-t100-c20.json加载真实交易

---

## 前置要求

1. **编译环境**：
   ```bash
   # Ubuntu/Linux
   sudo apt-get install build-essential

   # Windows
   # 安装MinGW或TDM-GCC
   ```

2. **JSON测试文件**：
   确保 `core/uniswap-t100-c20.json` 文件存在

3. **Go环境**：
   Go 1.13 或更高版本

---

## 测试方式一：直接对比测试（推荐）

这是最直观的测试方法，会自动运行100次迭代，并输出详细的对比结果。

### 运行命令

```bash
cd core
go test -v -run TestRealTxComparison
```

### 预期输出示例

```
=========================================
Real Transaction Execution Comparison
=========================================
Transaction Data: 0x38ed1739000000000000000000000000000000000000000000000004e762...
To Address: 0xff00000000000000000000000000000000000022
Gas Limit: 0x0f4240
Running 100 iterations...

Baseline (Standard GETH):
  Total Time:   254.783ms
  Average Time: 2.547ms
  Gas Used:     145827

Forerunner (Optimized):
  Total Time:   128.394ms
  Average Time: 1.283ms
  Gas Used:     145827

Performance Improvement:
  Speedup:   1.98x
  Reduction: 49.60%
=========================================
```

### 解读结果

- **Total Time**: 100次迭代的总耗时
- **Average Time**: 平均每次交易执行耗时
- **Gas Used**: 交易消耗的gas（两种方式应该相同）
- **Speedup**: 加速比（>1表示Forerunner更快）
- **Reduction**: 耗时减少的百分比

---

## 测试方式二：标准Benchmark测试

使用Go的benchmark框架进行更精确的性能测试。

### 运行Baseline（普通GETH）性能测试

```bash
cd core
go test -bench=BenchmarkRealTxBaseline -benchmem -benchtime=10s
```

### 运行Forerunner（优化版）性能测试

```bash
cd core
go test -bench=BenchmarkRealTxForerunner -benchmem -benchtime=10s
```

### 运行所有Benchmark测试

```bash
cd core
go test -bench=BenchmarkRealTx -benchmem -benchtime=10s
```

### 输出示例

```
BenchmarkRealTxBaseline-8       5000    2547839 ns/op    418372 B/op    6543 allocs/op
BenchmarkRealTxForerunner-8    10000    1283947 ns/op    389456 B/op    5821 allocs/op
```

解读：
- **第一列**：测试名称（-8表示8个CPU核心）
- **第二列**：执行次数
- **第三列**：每次操作平均耗时（纳秒）
- **第四列**：每次操作平均内存分配（字节）
- **第五列**：每次操作平均分配次数

**计算加速比**：2547839 / 1283947 ≈ 1.98x

---

## 使用不同的JSON测试文件

如果您想测试其他交易，可以修改代码中的JSON文件路径。

### 修改方式

编辑 `core/tx_benchmark_test.go`，找到以下几处：

```go
// 在 TestRealTxComparison 函数中 (第266行)
jsonTest, err := loadJSONTest("uniswap-t100-c20.json")

// 在 BenchmarkRealTxBaseline 函数中 (第372行)
jsonTest, err := loadJSONTest("uniswap-t100-c20.json")

// 在 BenchmarkRealTxForerunner 函数中 (第420行)
jsonTest, err := loadJSONTest("uniswap-t100-c20.json")
```

将 `"uniswap-t100-c20.json"` 替换为您的JSON文件名。

### JSON文件格式

JSON文件必须包含以下结构：

```json
{
  "test-name": {
    "env": {
      "currentGasLimit": "0x05f5e100",
      "currentNumber": "0x01",
      "currentTimestamp": "0x03e8",
      "currentCoinbase": "0x...",
      "currentDifficulty": "0x020000"
    },
    "pre": {
      "0xAddress1": {
        "balance": "0x...",
        "code": "0x...",
        "nonce": "0x00",
        "storage": {}
      }
    },
    "transaction": [
      {
        "data": "0x...",
        "gasLimit": "0x0f4240",
        "gasPrice": "0x0a",
        "nonce": "0x0",
        "secretKey": "0x...",
        "to": "0x...",
        "value": "0x00"
      }
    ]
  }
}
```

---

## 测试特定交易

如果JSON文件包含多笔交易，默认会使用第一笔。要测试其他交易，可以修改代码：

```go
// 在 TestRealTxComparison 函数中修改 (第283行)
firstTx := &jsonTest.Transaction[0]  // 改为 [1], [2], ... 测试其他交易
```

---

## 调整测试参数

### 修改迭代次数

```go
// 在 TestRealTxComparison 函数中修改 (第304行)
iterations := 100  // 改为您想要的迭代次数
```

### 调整Forerunner优化参数

在 `executeTransactionForerunner` 函数中 (第224-235行)：

```go
vmConfig := vm.Config{
    MSRAVMSettings: vm.MSRAVMConfig{
        EnablePreplay:     true,   // 启用预执行
        CmpReuse:          true,   // 启用计算复用
        HasherParallelism: 16,     // 并行哈希线程数 (0-32)
        PipelinedBloom:    true,   // 启用流水线Bloom过滤器
        NoOverMatching:    true,   // 禁用过度匹配
        ParallelizeReuse:  false,  // 并行竞争模式（true=同时执行baseline和reuse）
    },
}
```

### 优化参数说明

| 参数 | 默认值 | 说明 | 影响 |
|------|--------|------|------|
| `EnablePreplay` | true | 启用预执行功能 | 提前执行交易以缓存结果 |
| `CmpReuse` | true | 启用计算复用 | 从缓存中读取之前的计算结果 |
| `HasherParallelism` | 16 | 并行哈希线程数 | 加速Merkle树哈希计算（推荐16） |
| `PipelinedBloom` | true | 流水线Bloom过滤器 | 加速Bloom过滤器哈希 |
| `NoOverMatching` | true | 禁用过度匹配 | 减少不必要的匹配尝试 |
| `ParallelizeReuse` | false | 并行竞争模式 | baseline和reuse同时执行，取先完成者 |

---

## 真实交易信息

`uniswap-t100-c20.json` 包含的第一笔交易是一个**Uniswap V2 交易**：

```
函数: swapExactTokensForTokens
功能: 精确输入代币数量进行兑换
调用合约: Uniswap V2 Router
涉及合约:
  - Uniswap V2 Pair 合约
  - ERC-20 代币合约
Gas Limit: 0x0f4240 (1,000,000)
```

这是一个复杂的交易，涉及：
- 多次合约调用
- 状态读写
- 代币转账
- 流动性池计算

是测试Forerunner优化效果的理想案例。

---

## 故障排除

### 1. 编译错误：gcc not found

**Windows系统**：
```bash
# 安装TDM-GCC
# 下载地址: https://jmeubank.github.io/tdm-gcc/
# 或使用MinGW-w64

# 添加到PATH环境变量
set PATH=%PATH%;C:\TDM-GCC-64\bin
```

**Linux系统**：
```bash
sudo apt-get install build-essential
```

### 2. JSON文件找不到

确保在 `core` 目录下运行测试，或使用绝对路径：

```go
jsonTest, err := loadJSONTest("E:\\full\\path\\to\\uniswap-t100-c20.json")
```

### 3. 测试超时

```bash
# 增加超时时间
go test -v -run TestRealTxComparison -timeout 30m
```

### 4. 内存不足

Forerunner平均消耗约67GB内存。如果遇到OOM错误：
- 使用至少128GB内存的机器
- 减少迭代次数（修改 `iterations` 变量）
- 关闭并行模式（`ParallelizeReuse: false`）

### 5. 交易执行失败

某些交易可能会失败（例如，需要特定的区块状态）。这是正常的，代码会记录错误但继续测试：

```
Baseline execution iteration 5 had error (may be expected): insufficient funds
```

只要大部分迭代成功，结果就是有效的。

---

## 性能测试最佳实践

1. **预热运行**：第一次运行可能较慢（JIT编译、缓存预热），建议忽略
2. **多次测试**：运行多次测试取平均值，避免偶然因素
3. **隔离环境**：测试时关闭其他占用CPU/内存的程序
4. **监控资源**：使用 `top`、`htop` 或任务管理器监控资源使用
5. **记录结果**：保存测试输出以进行对比分析

---

## 与论文结果对比

根据SOSP 2021论文，Forerunner在真实以太坊工作负载上的表现：

| 指标 | 论文结果 | 您的测试 |
|------|----------|----------|
| 平均加速比 | 1.5x - 3.5x | ？ |
| 复杂交易加速比 | 2x - 4x | ？ |
| 简单转账加速比 | 1.2x - 1.5x | ？ |

运行测试后，您可以将结果与论文对比！

---

## 扩展测试

### 测试多笔交易

创建一个循环来测试JSON文件中的所有交易：

```go
for i, tx := range jsonTest.Transaction {
    fmt.Printf("Testing transaction %d...\n", i)
    // 测试代码...
}
```

### 测试不同优化组合

创建多个配置进行对比：

```go
configs := []vm.MSRAVMConfig{
    {EnablePreplay: false, CmpReuse: false}, // Baseline
    {EnablePreplay: true, CmpReuse: false},  // Only Preplay
    {EnablePreplay: false, CmpReuse: true},  // Only Reuse
    {EnablePreplay: true, CmpReuse: true},   // Full Forerunner
}
```

---

## 进一步阅读

- [Forerunner论文](https://dl.acm.org/doi/10.1145/3477132.3483564) - SOSP 2021
- [项目README](README.md) - 完整的构建和运行说明
- [评估指南](evaluation/Introduction%20of%20Evaluation.md) - 完整的评估流程
- [以太坊JSON测试格式](https://ethereum-tests.readthedocs.io/) - 测试文件格式说明

---

## 测试结果示例

运行测试后，您应该看到类似以下的输出：

```
=== RUN   TestRealTxComparison
=========================================
Real Transaction Execution Comparison
=========================================
Transaction Data: 0x38ed1739000000000000000000000000000000000000000000000004e762...
To Address: 0xff00000000000000000000000000000000000022
Gas Limit: 0x0f4240
Running 100 iterations...

Baseline (Standard GETH):
  Total Time:   254.783ms
  Average Time: 2.547ms
  Gas Used:     145827

Forerunner (Optimized):
  Total Time:   128.394ms
  Average Time: 1.283ms
  Gas Used:     145827

Performance Improvement:
  Speedup:   1.98x
  Reduction: 49.60%
=========================================
--- PASS: TestRealTxComparison (12.34s)
PASS
```

---

## 联系与反馈

如遇到问题或需要帮助，请参考：
- GitHub Issues: https://github.com/microsoft/Forerunner/issues
- 项目文档: https://github.com/microsoft/Forerunner

---

## 快速开始命令

```bash
# 1. 进入core目录
cd core

# 2. 运行对比测试（推荐）
go test -v -run TestRealTxComparison

# 3. 或运行benchmark测试
go test -bench=BenchmarkRealTx -benchmem -benchtime=10s
```

就这么简单！测试会自动加载JSON文件中的第一笔交易，并对比两种执行方式的性能。
