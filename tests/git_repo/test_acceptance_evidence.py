import hashlib
import json
import os
import unittest
from datetime import datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path


FIXTURES = Path(__file__).parent / 'fixtures'
SUMMARY = hashlib.sha256('# Summary\n合成测试资料。'.encode()).hexdigest()


def read(path):
    return json.loads(path.read_bytes(), parse_float=Decimal)


@unittest.skipUnless(os.getenv('G14_PAIR'), 'requires saved G14 paired reports and read-only snapshots')
class PairedRetrieval(unittest.TestCase):
    def test_third_rank(self):
        root = Path(os.environ['G14_PAIR'])
        run = root / 'run1'
        targets = read(run / 'targets.json')
        for name in ('queries', 'manifest'):
            self.assertEqual(hashlib.sha256((FIXTURES / (name + '.json')).read_bytes()).hexdigest(), targets[name])
        questions = [q['qid'] for q in read(FIXTURES / 'queries.json')]
        expected = {d['doc_key']: {d['sha256'], SUMMARY} for d in read(FIXTURES / 'manifest.json')}
        chunks = [line.split('|') for line in (root / 'chunks').read_text().splitlines()]
        self.assertEqual(targets['manual']['config'], targets['git']['config'])
        self.assertFalse(targets['manual']['docs'].keys() & targets['git']['docs'].keys())
        self.assertEqual(len(questions), 32)
        self.assertEqual(len(expected), 16)
        reports = []
        for side in ('manual', 'git'):
            docs = targets[side]['docs']
            self.assertCountEqual([doc['key'] for doc in docs.values()], expected.keys())
            for doc_id, doc in docs.items():
                self.assertCountEqual(doc['chunks'].values(), expected[doc['key']])
                self.assertCountEqual([(cid, digest) for did, cid, digest in chunks if did == doc_id],
                                      doc['chunks'].items())
            report = read(run / (side + '-report.json'))
            self.assertEqual(report['side'], side)
            for name in ('queries', 'manifest'):
                self.assertEqual(report[name], targets[name])
            self.assertEqual([row['qid'] for row in report['rows']], questions)
            self.assertEqual(report['applied'], 32)
            for row in report['rows']:
                self.assertIs(row['applied'], True)
                self.assertEqual(row['rank'], 1)
                self.assertEqual(row['candidate_count'], 32)
                self.assertEqual([h['rank'] for h in row['hits']], [1, 2, 3])
                for hit in row['hits']:
                    self.assertIn(hit['sha256'], expected[hit['doc_key']])
            reports.append(report)
        self.assertEqual(reports[0]['fingerprint'], reports[1]['fingerprint'])
        self.assertEqual((root / 'vectors1').read_bytes(), (root / 'vectors2').read_bytes())
        vectors = [line.split('|') for line in (root / 'vectors1').read_text().splitlines()]
        self.assertCountEqual([row[1] for row in vectors],
                              [cid for doc in targets['git']['docs'].values() for cid in doc['chunks']])
        for row in vectors:
            self.assertEqual(row[3:], ['1024', 't'])
        for left, right in zip(reports[0]['rows'], reports[1]['rows']):
            for a, b in zip(left['hits'][:2], right['hits'][:2]):
                self.assertEqual((a['doc_key'], a['sha256']), (b['doc_key'], b['sha256']))
            a, b = left['hits'][2], right['hits'][2]
            print(json.dumps(dict(qid=left['qid'], sources=[a['doc_key'], b['doc_key']],
                                  hashes=[a['sha256'], b['sha256']], scores=[str(a['score']), str(b['score'])],
                                  delta=str(b['score'] - a['score']), equal_score=a['score'] == b['score'],
                                  source_changed=a['doc_key'] != b['doc_key'], content_changed=a['sha256'] != b['sha256'])))


def instant(text):
    return datetime.fromisoformat(text.strip().replace('Z', '+00:00'))


@unittest.skipUnless(os.getenv('G14_RUN'), 'requires disposable G14 failure and restart snapshots')
class Recovery(unittest.TestCase):
    def setUp(self):
        self.root = Path(os.environ['G14_RUN'])

    def snapshot(self, name):
        return read(self.root / (name + '.json'))

    def test_transport_exhaustion(self):
        attempts = [self.snapshot('retry' + str(i)) for i in (1, 2, 3)]
        exhausted = self.snapshot('exhausted')
        posts = [line.split('[', 1)[1].split(']', 1)[0] for line in (self.root / 'git.log').read_text().splitlines()
                 if 'POST /test/retry.git/git-upload-pack ' in line]
        self.assertGreaterEqual(len(posts), 4)
        for count, minutes in enumerate((1, 5, 15), 1):
            attempt = attempts[count - 1]
            retry = attempt['retry']
            self.assertEqual(retry['count'], count)
            due = instant(retry['at'])
            self.assertGreaterEqual(due - instant(attempt['checked_at']), timedelta(minutes=minutes))
            pack_time = datetime.strptime(posts[count - 1], '%d/%b/%Y %H:%M:%S').replace(
                tzinfo=timezone(timedelta(hours=8)))
            self.assertLess(abs(due - pack_time - timedelta(minutes=minutes)), timedelta(seconds=5))
            following = attempts[count] if count < 3 else exhausted['state']
            self.assertGreaterEqual(instant(following['checked_at']), due)
        self.assertEqual(exhausted['pack'], 4)
        self.assertNotIn('retry', exhausted['state'])
        self.assertEqual(exhausted['error'], 'git_retry_exhausted')
        self.assertEqual(exhausted['alerts'], ['git_retry_exhausted'])
        recovered = self.snapshot('recovered')
        self.assertEqual(recovered['state']['status'], 'completed')
        self.assertEqual(recovered['state']['trigger'], 'manual')
        self.assertFalse(recovered['error'])
        self.assertFalse(recovered['alerts'])
        self.assertEqual(recovered['total'], exhausted['total'] + 1)

    def test_missed_periods(self):
        stop, resume = (instant((self.root / key).read_text()) for key in ('stop', 'resume'))
        self.assertGreaterEqual(int(resume.timestamp() // 300) - int(stop.timestamp() // 300), 2)
        before, after = (self.snapshot('period-' + side) for side in ('before', 'after'))
        self.assertLess(instant(before['checked_at']), stop)
        self.assertGreaterEqual(instant(after['checked_at']), resume)
        self.assertEqual(after['trigger'], 'system')
        self.assertEqual(after['status'], 'completed')
        self.assertEqual(int((self.root / 'period-after-count').read_text()),
                         int((self.root / 'period-before-count').read_text()) + 1)
        self.assertEqual(self.snapshot('history-before'), self.snapshot('history-after'))
        self.assertEqual(self.snapshot('period-before-docs'), self.snapshot('period-after-docs'))

    def test_parser_failure_and_page_retry(self):
        before, after = (self.snapshot('ui-' + side) for side in ('before', 'after'))
        self.assertIn('engine=builtin code=DOCREADER_UNAVAILABLE', (self.root / 'parser-errors.log').read_text())
        self.assertIn('MarkdownParser', (self.root / 'parser-healthy.log').read_text())
        self.assertIn('MarkdownParser', (self.root / 'parser-recovered.log').read_text())
        for field in ('id', 'preview_id', 'sha'):
            self.assertEqual(before[field], after[field])
        self.assertEqual(before['status'], 'failed')
        self.assertEqual(after['status'], 'completed')
        self.assertGreater(after['generation'], before['generation'])
        failed, skipped = sorted(before['results'], key=lambda item: item['ordinal'])
        done, unchanged = sorted(after['results'], key=lambda item: item['ordinal'])
        self.assertEqual(failed['path'], 'docs/field-01.md')
        self.assertEqual(failed['reason'], 'native_failed')
        self.assertTrue(failed['retryable'] and failed['retrieval_interrupted'])
        self.assertEqual(skipped['status'], 'skipped')
        self.assertEqual(skipped, unchanged)
        self.assertEqual(done['path'], failed['path'])
        self.assertEqual(done['ordinal'], failed['ordinal'])
        self.assertNotEqual(failed['published_sha'], before['sha'])
        self.assertEqual(done['status'], 'completed')
        self.assertEqual(done['published_sha'], after['sha'])
        calls = (self.root / 'page-post.log').read_text().splitlines()
        self.assertEqual(len(calls), 1)
        self.assertIn('/git/previews/' + before['preview_id'] + '/task/retry', calls[0])
        self.assertIn('status_code=200', calls[0])
        left, right = ({d['metadata']['path']: d for d in self.snapshot('ui-' + side + '-docs')}
                       for side in ('before', 'after'))
        self.assertEqual(left[skipped['path']], right[skipped['path']])
        self.assertEqual(left[failed['path']]['enable_status'], 'disabled')
        self.assertEqual(right[done['path']]['enable_status'], 'enabled')
        self.assertEqual(right[done['path']]['parse_status'], 'completed')
