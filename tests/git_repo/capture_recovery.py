import argparse
import http.client
import json
import os
from pathlib import Path
from uuid import UUID


def get(path):
    conn = http.client.HTTPConnection('127.0.0.1', 18770, timeout=30)
    try:
        conn.request('GET', '/api/v1/' + path, headers={'Authorization': 'Bearer ' + os.environ['G14_ADMIN_TOKEN']})
        response = conn.getresponse()
        if response.status != 200:
            raise ValueError(f'HTTP {response.status}')
        return json.load(response)
    finally:
        conn.close()


def save(root, name, value):
    with (root / (name + '.json')).open('x') as output:
        json.dump(value, output, ensure_ascii=False)


def capture(root, source_id, stage):
    path = 'datasource/' + str(UUID(source_id))
    source = get(path)
    repo = {'period': 'period', 'ui': 'parser'}.get(stage.split('-')[0], 'retry')
    settings = source['config']['settings']
    if (source['type'] != 'git_repo' or settings['branch'] != 'sample' or
            settings['repo_url'] != f'https://127.0.0.1:19443/test/{repo}.git'):
        raise ValueError('Wrong synthetic source')
    state = source['last_sync_result']
    if stage.startswith('retry'):
        if state['retry']['count'] != int(stage[-1]):
            raise ValueError('Unexpected retry number')
        save(root, stage, state)
        return
    if repo == 'retry':
        history = get(path + '/git/tasks')
        pack = (root / 'git.log').read_text().count('POST /test/retry.git/git-upload-pack ')
        save(root, stage, dict(state=state, error=source.get('error_message'), alerts=history['alerts'],
                               total=history['total'], pack=pack))
        return
    kb = str(UUID(source['knowledge_base_id']))
    docs = get(f'knowledge-bases/{kb}/knowledge?page=1&page_size=100')['data']
    if not docs or any(d['metadata']['datasource_id'] != source_id for d in docs):
        raise ValueError('Expected only documents from the isolated source')
    if repo == 'parser':
        task = get(path + '/git/tasks/latest')
        if task['status'] != ('failed' if stage == 'ui-before' else 'completed'):
            raise ValueError('Task has not reached the expected state')
        save(root, stage, task)
        save(root, stage + '-docs', docs)
        return
    if source['config']['git_sync']['schedule'] != '0 */5 * * * *':
        raise ValueError('Expected five minute schedule')
    history = get(path + '/git/tasks')
    count = (root / 'git.log').read_text().count('GET /test/period.git/info/refs?service=git-upload-pack ')
    save(root, stage, state)
    save(root, stage.replace('period', 'history'), history)
    save(root, stage + '-docs', docs)
    with (root / (stage + '-count')).open('x') as output:
        output.write(str(count))


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('source_id')
    parser.add_argument('stage', choices=('period-before', 'period-after', 'ui-before', 'ui-after',
                                          'retry1', 'retry2', 'retry3', 'exhausted', 'recovered'))
    args = parser.parse_args()
    capture(Path(os.environ['G14_RUN']), args.source_id, args.stage)
