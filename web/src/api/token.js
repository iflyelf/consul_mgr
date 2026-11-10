import request from '@/utils/request'

// 令牌列表（含创建人）
export function listTokens() {
  return request({ url: '/tokens', method: 'get' })
}

// 生成令牌（返回明文，仅一次）
export function createToken(data) {
  return request({ url: '/tokens', method: 'post', data })
}

// 吊销令牌
export function revokeToken(id) {
  return request({ url: `/tokens/${id}`, method: 'delete' })
}

// 批量删除令牌
export function batchDeleteTokens(ids) {
  return request({ url: '/tokens/batch-delete', method: 'post', data: { ids } })
}
