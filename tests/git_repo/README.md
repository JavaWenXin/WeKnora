# Git Markdown 检索对照

在仓库根目录运行离线测试，使用 Python 3.10 或更新版本，仅依赖标准库。

```sh
python3 -I -B -m unittest discover -s tests/git_repo
```

在线验收仅用于 `http://127.0.0.1:18770` 的隔离实例。准备两个新文档库，A 手工上传 `fixtures/docs` 的原始字节，B 按 `fixtures/manifest.json` 的路径和提交预览、确认发布。测试仓库使用 `https://corpus.test/test/corpus.git`，分支 `sample`。两库使用相同的 1024 维嵌入模型、固定摘要、PostgreSQL 双路索引和 512/64 分块。逐份核实解析、索引及来源后才登记。修改任一配置须重新建立两侧基线。

在仓库外的空目录 `$RUN` 创建仅操作者可读的 `targets.json`。结构示例见 `test_regression_g07.py` 的 `setUp`。`url` 为上述回环地址，`rank` 为重排模型 UUID，`queries` 和 `manifest` 为两个 JSON 文件原始字节的 SHA-256。`manual` 与 `git` 分别记录 `kb`、从 API 读回的 `config` 和按文档 ID 索引的 `docs`。每份文档的 `key` 对应清单 `doc_key`，`chunks` 将正文和摘要分块 ID 映射到完整 UTF-8 正文的 SHA-256。Git 文档另登记 `source_url`、`source_id` 和 `external_id`。登记表是受信输入，运行前须与实例复核。

通过环境注入仅有两库检索权限的 `G07_API_KEY`，设置 `KB_A` 和 `KB_B`。在 `tests/git_repo` 下执行以下命令，每次使用新目录。

```sh
set -eu
export WEKNORA_URL=http://127.0.0.1:18770 RERANK=1
: "${RUN:?}" "${KB_A:?}" "${KB_B:?}" "${G07_API_KEY:?}"
WEKNORA_KB="$KB_A" python3 -I regression.py --suite fixtures/queries.json --manifest fixtures/manifest.json --baseline "$RUN/manual.json" --report "$RUN/manual-report.json"
WEKNORA_KB="$KB_B" python3 -I regression.py --suite fixtures/queries.json --manifest fixtures/manifest.json --compare "$RUN/manual.json" --report "$RUN/git-report.json"
```

按返回顺序保留前三名，关键词与逻辑来源同时匹配才计入排名。`candidate_count` 记录实际重排候选数。逐题复核排名下降、错误来源和分块变化。退出成功表示请求及校验完成，发布前仍需解释每项退化。

比较前逐题核对实际候选数，不同则退出。`source_changes` 和 `content_changes` 分别列出逻辑文档和正文哈希变化的名次，任一列表非空时 `changed` 为真。纯分数差异请查两份逐题报告。见 [G07 合成样本对照结果](results-2026-12-28.md)。
