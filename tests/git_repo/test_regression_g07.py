import contextlib
import hashlib
import importlib.util
import io
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
from uuid import uuid4

ROOT = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location('regression', ROOT / 'regression.py')
r = importlib.util.module_from_spec(spec)
spec.loader.exec_module(r)


def digest(data):
    return hashlib.sha256(data).hexdigest()


class G07(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.p = Path(temp.name)
        f = ROOT / 'fixtures'
        self.t = dict(url='http://127.0.0.1:18770', rank=str(uuid4()))
        for name in ('queries', 'manifest'):
            data = (f / (name + '.json')).read_bytes()
            (self.p / name).write_bytes(data)
            self.t[name] = digest(data)
        self.docs = json.loads((self.p / 'manifest').read_bytes())
        for side in ('manual', 'git'):
            docs = {}
            for x in self.docs:
                data = (f / x['path']).read_bytes()
                self.assertEqual(digest(data), x['sha256'])
                docs[str(uuid4())] = dict(key=x['doc_key'], chunks={str(uuid4()): digest(data)})
                if side == 'git':
                    link = f"https://corpus.test/test/corpus/src/commit/{x['commit']}/{x['path']}"
                    list(docs.values())[-1].update(source_url=link, source_id='fixture', external_id=x['doc_key'])
            config = dict(dimension=1024, embedding_model_id='embed', summary_model_id='fixed',
                          chunking_config=dict(chunk_size=512, chunk_overlap=64, separators=['\n\n', '\n']),
                          indexing_strategy=dict(keyword_enabled=True, vector_enabled=True,
                                                 graph_enabled=False, wiki_enabled=False),
                          question_generation_config=dict(enabled=False), extract_config=dict(enabled=False),
                          auto_tag_config=dict(enabled=False), vector_store_engine_type='postgres')
            self.t[side] = dict(kb=str(uuid4()), docs=docs, config=config)
        self.env = dict(WEKNORA_URL=self.t['url'], WEKNORA_KB=self.t['manual']['kb'],
                        G07_API_KEY='private', WEKNORA_API_KEY='forbidden', RERANK='1')
        network = patch('socket.create_connection', side_effect=AssertionError)
        network.start()
        self.addCleanup(network.stop)

    def invoke(self, compare=False):
        (self.p / 'targets.json').write_text(json.dumps(self.t))
        argv = ['regression.py', '--suite', str(self.p / 'queries'), '--manifest', str(self.p / 'manifest'),
                '--report', str(self.p / ('b' if compare else 'a')), '--compare' if compare else '--baseline', str(self.p / 'base')]
        with patch.dict(os.environ, self.env, clear=True), patch('sys.argv', argv), contextlib.redirect_stdout(io.StringIO()):
            r.main()

    def reject(self, compare=False):
        with self.assertRaisesRegex(SystemExit, 'G07'):
            self.invoke(compare)

    def test_guards(self):
        for name, value in [('WEKNORA_URL', ''), ('G07_API_KEY', ''), ('WEKNORA_KB', ''),
                            ('WEKNORA_URL', 'https://production.invalid'), ('WEKNORA_KB', str(uuid4()))]:
            with self.subTest(name=name), patch.dict(self.env, {name: value}):
                self.reject()
        for kb in (self.t['manual']['kb'], '00000000-0000-0000-0000-000000000000'):
            with patch.dict(self.t['git'], kb=kb):
                self.reject()
        for k in ('queries', 'manifest'):
            with patch.dict(self.t, {k: '0' * 64}):
                self.reject()
        self.t['git']['config']['dimension'] = 512
        self.reject()

    def test_questions(self):
        file = self.p / 'queries'
        qs = json.loads(file.read_bytes())
        for items in (qs[:-1], qs + [qs[0]]):
            file.write_text(json.dumps(items))
            self.t['queries'] = digest(file.read_bytes())
            self.reject()

    def test_source_and_full_text(self):
        hit = dict(title='same', text='表格' * 4000 + '答案', doc_key='wrong')
        self.assertTrue(hasattr(r, 'first_correct_rank'))
        self.assertEqual(r.first_correct_rank([hit, dict(hit, doc_key='ok')], ['答案'], ['ok']), 2)
        self.assertIsNone(r.first_correct_rank([hit] * 3 + [dict(hit, doc_key='ok')], ['答案'], ['ok']))

    def response(self, applied):
        side = self.t['manual' if self.env['WEKNORA_KB'] == self.t['manual']['kb'] else 'git']
        kid, doc = next(iter(side['docs'].items()))
        text = (ROOT / 'fixtures' / self.docs[0]['path']).read_text()
        hit = dict(id=next(iter(doc['chunks'])), knowledge_id=kid, knowledge_base_id=side['kb'], content=text, score=0.9)
        hit.update(knowledge_channel='git_repo' if 'source_url' in doc else 'web', knowledge_source='')
        return dict(success=True, data=[hit], meta=dict(rerank=dict(applied=applied, candidate_count=32, model_id=self.t['rank'])))

    def test_incomplete(self):
        for error in (OSError(), self.response(False), dict(success=False)):
            with patch.object(r, 'g07_request', create=True, side_effect=[self.response(True)] * 31 + [error]):
                self.reject()
                self.assertFalse((self.p / 'base').exists())

    def test_summary_keeps_rank(self):
        text = '# Summary\n合成测试资料。'
        for side in ('manual', 'git'):
            for doc in self.t[side]['docs'].values():
                doc['chunks']['summary-' + doc['key']] = digest(text.encode())
        response = self.response(True)
        response['data'].insert(0, dict(response['data'][0], id='summary-field-01', content=text))
        with patch.object(r, 'g07_request', create=True, return_value=response):
            self.invoke()
        self.assertEqual(json.loads((self.p / 'base').read_text())['rows'][0]['rank'], 2)

    def test_redirect(self):
        with patch('http.client.HTTPConnection') as conn:
            conn.return_value.getresponse.return_value.status = 302
            self.reject()
            self.assertEqual(conn.return_value.request.call_count, 1)

    def test_invalid_hits(self):
        for change in (dict(knowledge_id='unknown'), dict(knowledge_base_id='other'),
                       dict(content='truncated'), dict(id='unknown'), dict(score=float('nan')),
                       dict(knowledge_channel='git_repo')):
            response = self.response(True)
            response['data'][0].update(change)
            with self.subTest(fields=list(change)), patch.object(r, 'g07_request', return_value=response):
                self.reject()

    def test_git_link_and_candidates(self):
        with patch.object(r, 'g07_request', return_value=self.response(True)):
            self.invoke()
        self.env['WEKNORA_KB'] = self.t['git']['kb']
        response = self.response(True)
        response['data'][0]['knowledge_source'] = 'https://corpus.test/wrong'
        with patch.object(r, 'g07_request', return_value=response):
            self.reject(True)
        self.assertEqual(json.loads((self.p / 'base').read_text())['rows'][0]['candidate_count'], 32)

    def test_loopback_fixture_requires_one_pinned_origin(self):
        docs = list(self.t['git']['docs'].values())
        for doc in docs:
            doc['source_url'] = doc['source_url'].replace('corpus.test', '127.0.0.1:19443')
        self.reject()
        self.t['fixture_origin'] = 'https://127.0.0.1:19443'
        with patch.dict(docs[0], source_url=docs[0]['source_url'].replace('19443', '19444')):
            self.reject()
        with patch.object(r, 'g07_request', return_value=self.response(True)):
            self.invoke()

    def test_missing_config(self):
        for side in ('manual', 'git'):
            self.t[side]['config'] = {'dimension': 1024}
        with patch.object(r, 'g07_request', return_value=self.response(True)):
            self.reject()

    def test_inconsistent_baseline(self):
        with patch.object(r, 'g07_request', return_value=self.response(True)):
            self.invoke()
        path = self.p / 'base'
        base = json.loads(path.read_bytes())
        base['rows'][0]['rank'] = None
        path.write_text(json.dumps(base))
        self.env['WEKNORA_KB'] = self.t['git']['kb']
        with patch.object(r, 'g07_request', return_value=self.response(True)):
            self.reject(True)

    def test_compare(self):
        with patch.object(r, 'g07_request', create=True, return_value=self.response(True)):
            self.invoke()
        base = (self.p / 'base').read_text()
        self.assertNotIn('清洗探头', base)
        self.assertNotIn('private', base)
        self.assertEqual(json.loads(base)['applied'], 32)
        self.env['WEKNORA_KB'] = self.t['git']['kb']
        with patch.dict(self.t, rank=str(uuid4())):
            self.reject(True)
        with patch.object(r, 'g07_request', create=True, return_value=self.response(True)):
            self.invoke(True)
        self.assertEqual(len(json.loads((self.p / 'b').read_text())['comparison']), 32)

    def test_candidate_drift(self):
        with patch.object(r, 'g07_request', return_value=self.response(True)):
            self.invoke()
        self.env['WEKNORA_KB'] = self.t['git']['kb']
        response = self.response(True)
        response['meta']['rerank']['candidate_count'] = 31
        with patch.object(r, 'g07_request', return_value=response):
            self.reject(True)
        self.assertFalse((self.p / 'b').exists())

    def test_same_summary_different_source(self):
        text = '# Summary\n合成测试资料。'
        for side in ('manual', 'git'):
            for doc in self.t[side]['docs'].values():
                doc['chunks']['summary-' + doc['key']] = digest(text.encode())
        for side, index in [('manual', 0), ('git', 1)]:
            target = self.t[side]
            self.env['WEKNORA_KB'] = target['kb']
            kid, doc = list(target['docs'].items())[index]
            response = self.response(True)
            response['data'].append(dict(response['data'][0], id='summary-' + doc['key'], knowledge_id=kid, content=text))
            with patch.object(r, 'g07_request', return_value=response):
                self.invoke(side == 'git')
        row = json.loads((self.p / 'b').read_bytes())['comparison'][0]
        self.assertTrue(row['changed'])
        self.assertEqual(row['source_changes'], [2])
        self.assertEqual(row['content_changes'], [])
