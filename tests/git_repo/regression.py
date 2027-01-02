import argparse
import hashlib
import http.client
import math
from pathlib import Path
from uuid import UUID
import json
import os
import sys

def first_correct_rank(hits, keywords, expected_doc_keys):
    return next((i for i, h in enumerate(hits[:3], 1)
                 if h['doc_key'] in expected_doc_keys and any(k in h['text'] for k in keywords)), None)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def require(condition, reason):
    if not condition:
        sys.exit('G07 ' + reason)


def g07_request(kb, key, body):
    conn = http.client.HTTPConnection('127.0.0.1', 18770, timeout=300)
    try:
        conn.request('POST', f'/api/v1/knowledge-bases/{kb}/hybrid-search', json.dumps(body).encode(),
                     {'Content-Type': 'application/json', 'X-API-Key': key})
        response = conn.getresponse()
        require(response.status == 200, f'HTTP {response.status}')
        return json.load(response)
    finally:
        conn.close()


def g07_inputs(args):
    require(args.suite and args.manifest and args.report and bool(args.baseline) != bool(args.compare), '参数不完整或冲突')
    report = Path(args.report).absolute()
    base = Path(args.baseline or args.compare).absolute()
    require(base.parent == report.parent and base != report and not report.exists() and
            not (args.baseline and base.exists()), '请在同一轮次目录使用新文件名')
    targets = json.loads((report.parent / 'targets.json').read_bytes())
    key = os.environ.get('G07_API_KEY', '').strip()
    require(key and os.getenv('WEKNORA_URL') == targets['url'] == 'http://127.0.0.1:18770'
            and os.getenv('RERANK') == '1', '测试地址、重排或专用凭据不符合要求')
    side = 'manual' if args.baseline else 'git'
    a, b = targets['manual'], targets['git']
    require(os.getenv('WEKNORA_KB') == targets[side]['kb'] and a['kb'] != b['kb'] and
            a['config'] == b['config'] and a['config']['dimension'] == 1024 and
            not a['docs'].keys() & b['docs'].keys(), '知识库或配置不匹配')
    cfg = a['config']
    require(cfg['embedding_model_id'] and cfg['summary_model_id'] and cfg['vector_store_engine_type'] == 'postgres'
            and cfg['chunking_config'] == dict(chunk_size=512, chunk_overlap=64, separators=['\n\n', '\n'])
            and cfg['indexing_strategy'] == dict(keyword_enabled=True, vector_enabled=True,
                                                graph_enabled=False, wiki_enabled=False)
            and all(cfg[k]['enabled'] is False for k in ('question_generation_config', 'extract_config', 'auto_tag_config')),
            '模型、分块或索引配置不符合实验条件')
    suite, manifest = Path(args.suite).read_bytes(), Path(args.manifest).read_bytes()
    require(digest(suite) == targets['queries'] and digest(manifest) == targets['manifest'], '题集或语料变更')
    qs, files = json.loads(suite), json.loads(manifest)
    docs = {x['doc_key']: x for x in files}
    require(len(files) == len(docs) == len({x['path'] for x in files}) == 16 and
            len({x['commit'] for x in files}) == 1, '清单重复或缺失')
    origin = targets.get('fixture_origin', 'https://corpus.test')
    require(origin in ('https://corpus.test', 'https://127.0.0.1:19443'), '合成仓地址无效')
    for target in (a, b):
        kb = target['kb']
        require(str(UUID(kb)) == kb and kb != '00000000-0000-0000-0000-000000000000', '非法库 ID')
        mapped = list(target['docs'].values())
        require(len(mapped) == len(docs) and {x['key'] for x in mapped} == docs.keys(), '文档映射不完整')
        for doc in mapped:
            entry = docs[doc['key']]
            if target is b:
                link = f"{origin}/test/corpus/src/commit/{entry['commit']}/{entry['path']}"
                require(entry['repo'] == 'corpus' and doc['source_url'] == link and doc['source_id']
                        and doc['external_id'], 'Git 来源不完整')
            else:
                require('source_url' not in doc, '手工文档来源异常')
            hashes = list(doc['chunks'].values())
            require(hashes.count(entry['sha256']) == 1, '原文与分块摘要不一致')
    def inventory(target):
        return {d['key']: sorted(d['chunks'].values()) for d in target['docs'].values()}
    require(inventory(a) == inventory(b), '分块清单不一致')
    require(len(qs) == len({q['qid'] for q in qs}) == len({q['query'] for q in qs}) >= 32, '题目不足或重复')
    for q in qs:
        require(all(isinstance(q[k], str) and q[k].strip() for k in ('qid', 'query')) and
                isinstance(q['keywords'], list) and q['keywords'] and all(isinstance(k, str) and k.strip() for k in q['keywords'])
                and isinstance(q['expected_doc_keys'], list) and q['expected_doc_keys'] and
                set(q['expected_doc_keys']) <= docs.keys(), '题目格式错误')
    require(str(UUID(targets['rank'])) == targets['rank'], '重排模型缺失')
    options = dict(match_count=20, rerank=dict(enabled=True, model_id=targets['rank'], top_k=3, threshold=0))
    fingerprint = digest(json.dumps([targets, options], sort_keys=True).encode())
    old = None
    if args.compare:
        baseline = json.loads(base.read_bytes())
        old = baseline['rows']
        require(baseline['side'] == 'manual' and baseline['fingerprint'] == fingerprint and
                baseline['applied'] == len(qs) and [x['qid'] for x in old] == [q['qid'] for q in qs] and
                all(x['applied'] is True and x['rank'] in (None, 1, 2, 3) for x in old), '手工基线不兼容')
        validate_baseline(baseline, qs, inventory(a))
    return targets, side, key, qs, options, fingerprint, old, report, base


def validate_baseline(baseline, qs, hashes):
    rows = baseline['rows']
    for q, row in zip(qs, rows):
        hits = row['hits']
        require(isinstance(hits, list) and len(hits) <= 3, '基线结果格式错误')
        for i, hit in enumerate(hits, 1):
            doc = hit['doc_key']
            require(hit['rank'] == i and hit['sha256'] in hashes[doc] and math.isfinite(hit['score'])
                    and isinstance(hit['keyword_match'], bool)
                    and hit['source_match'] is (doc in q['expected_doc_keys']), '基线来源或排名不一致')
        keyword = next((h['rank'] for h in hits if h['keyword_match']), None)
        rank = next((h['rank'] for h in hits if h['keyword_match'] and h['source_match']), None)
        require(row['keyword_rank'] == keyword and row['rank'] == rank, '基线排名与命中明细不一致')
    require(baseline['metrics'] == rank_metrics([x['rank'] for x in rows]) and
            baseline['keyword_metrics'] == rank_metrics([x['keyword_rank'] for x in rows]), '基线统计不一致')


def g07_row(q, target, response, model):
    qid = q['qid']
    require(response['success'] is True and isinstance(response['data'], list), qid + ' 检索失败')
    diag = response['meta']['rerank']
    require(diag['applied'] is True and diag['model_id'] == model, qid + ' 重排未按配置生效')
    hits = []
    for i, item in enumerate(response['data'][:3], 1):
        doc = target['docs'].get(item['knowledge_id'])
        require(doc and item['knowledge_base_id'] == target['kb'], qid + ' 来源不匹配')
        channel = 'git_repo' if 'source_url' in doc else 'web'
        require(item['knowledge_channel'] == channel and item['knowledge_source'] in ('', doc.get('source_url', '')),
                qid + ' 来源渠道或链接不匹配')
        text = item['content']
        require(isinstance(text, str) and text and digest(text.encode()) == doc['chunks'].get(item['id']), qid + ' 分块不匹配')
        require(math.isfinite(item['score']), qid + ' 分数异常')
        hits.append(dict(rank=i, doc_key=doc['key'], score=item['score'], text=text,
                         sha256=digest(text.encode()), source_match=doc['key'] in q['expected_doc_keys'],
                         keyword_match=any(k in text for k in q['keywords'])))
    rank = first_correct_rank(hits, q['keywords'], q['expected_doc_keys'])
    keyword = next((h['rank'] for h in hits if h['keyword_match']), None)
    for hit in hits:
        del hit['text']
    require(type(diag['candidate_count']) is int and diag['candidate_count'] >= len(hits), qid + ' 候选数量异常')
    return dict(qid=qid, applied=True, hits=hits, rank=rank, keyword_rank=keyword,
                candidate_count=diag['candidate_count'])


def rank_metrics(ranks):
    return {'n': len(ranks), 'hit@1': ranks.count(1), 'R@3': sum(bool(i) for i in ranks),
            'MRR@3': round(sum(1/i for i in ranks if i) / len(ranks), 6)}


def compare_g07_rows(manual, git):
    require(manual['qid'] == git['qid'] and manual['candidate_count'] == git['candidate_count'],
            git['qid'] + ' 题号或实际候选数量不一致')
    changes = {'source_changes': [], 'content_changes': []}
    for i in range(max(len(manual['hits']), len(git['hits']))):
        for kind, field in [('source_changes', 'doc_key'), ('content_changes', 'sha256')]:
            if (i >= len(manual['hits']) or i >= len(git['hits'])
                    or manual['hits'][i][field] != git['hits'][i][field]):
                changes[kind].append(i + 1)
    return dict(qid=git['qid'], manual=manual['rank'], git=git['rank'], changed=any(changes.values()), **changes)


def run_g07(args):
    targets, side, key, qs, options, fingerprint, old, report, base = g07_inputs(args)
    target = targets[side]
    rows = []
    for q in qs:
        response = g07_request(target['kb'], key, dict(options, query_text=q['query']))
        rows.append(g07_row(q, target, response, targets['rank']))
    result = dict(side=side, fingerprint=fingerprint, queries=targets['queries'], manifest=targets['manifest'],
                  metrics=rank_metrics([x['rank'] for x in rows]), applied=sum(x['applied'] for x in rows),
                  keyword_metrics=rank_metrics([x['keyword_rank'] for x in rows]), rows=rows)
    if old:
        result['comparison'] = [compare_g07_rows(y, x) for x, y in zip(rows, old)]
    for path in ([report] if old else [report, base]):
        with path.open('x', encoding='utf-8') as out:
            json.dump(result, out, indent=2, allow_nan=False)
    print(side, result['metrics'], '重排', result['applied'])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--baseline", metavar="FILE", help="把本次结果写成基线文件")
    ap.add_argument("--compare", metavar="FILE", help="与基线文件对比")
    for name in ('suite', 'manifest', 'report'):
        ap.add_argument('--' + name, metavar='FILE')
    args = ap.parse_args()
    try:
        run_g07(args)
    except (OSError, http.client.HTTPException, ValueError, TypeError, KeyError, AttributeError) as exc:
        sys.exit('G07 输入或响应异常 ' + type(exc).__name__)


if __name__ == '__main__':
    main()
