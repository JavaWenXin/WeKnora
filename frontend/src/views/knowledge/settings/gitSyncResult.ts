export function gitSyncNotice(result: { status: string, id?: string }) {
  if (result.status === 'unchanged') return 'datasource.gitRepo.noChanges'
  if (result.status === 'queued' && !result.id) return 'datasource.gitRepo.queued'
  return null
}
