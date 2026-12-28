import { onBeforeUnmount, ref, watch } from 'vue'
import { useAuthStore } from '@/stores/auth'

const sessionKeys = new Set([
  'weknora_user', 'weknora_tenant', 'weknora_selected_tenant_id', 'weknora_token', 'weknora_memberships',
])

export function useGitSession() {
  const auth = useAuthStore()
  const available = ref(false)
  const identity = ref(0)

  function matchesStorage() {
    if (!auth.hasRole('admin') || !auth.currentUserId || !auth.effectiveTenantId) return false
    try {
      const token = localStorage.getItem('weknora_token')
      const user = JSON.parse(localStorage.getItem('weknora_user') || 'null')
      const selected = localStorage.getItem('weknora_selected_tenant_id')
      const tenantId = selected || JSON.parse(localStorage.getItem('weknora_tenant') || 'null')?.id
      if (!token || user?.id !== auth.currentUserId || String(tenantId) !== String(auth.effectiveTenantId)) return false

      // Token refresh writes only to storage. A rotated JWT can still belong to this session.
      if (token !== auth.token) {
        const payload = token.split('.')[1].replace(/-/g, '+').replace(/_/g, '/')
        const claims = JSON.parse(atob(payload))
        if (claims.user_id !== user.id || (!selected && String(claims.tenant_id) !== String(tenantId))) return false
      }
      const memberships = JSON.parse(localStorage.getItem('weknora_memberships') || '[]')
      const member = memberships.find((item: { tenant_id: number }) => String(item.tenant_id) === String(tenantId))
      return member ? ['owner', 'admin'].includes(member.role) : user.can_access_all_tenants === true
    } catch {
      return false
    }
  }

  function checkSession() {
    available.value = matchesStorage()
    return available.value
  }

  function onStorage(event: StorageEvent) {
    if (event.key === null || sessionKeys.has(event.key)) checkSession()
  }

  watch([() => auth.currentUserId, () => auth.effectiveTenantId], () => {
    identity.value++
    checkSession()
  }, { flush: 'sync' })
  watch([() => auth.hasRole('admin'), () => auth.token], checkSession, { immediate: true, flush: 'sync' })
  window.addEventListener('storage', onStorage)
  window.addEventListener('pageshow', checkSession)
  onBeforeUnmount(() => {
    window.removeEventListener('storage', onStorage)
    window.removeEventListener('pageshow', checkSession)
  })
  function sessionGuard() {
    const revision = identity.value
    const user = auth.currentUserId
    const tenant = auth.effectiveTenantId
    return () => revision === identity.value && user === auth.currentUserId && tenant === auth.effectiveTenantId && checkSession()
  }

  return { available, identity, checkSession, sessionGuard }
}
