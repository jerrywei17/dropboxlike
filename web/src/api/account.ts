import { rpc } from './client'
import type { Account, Device } from './types'

export const accountApi = {
  get: () => rpc<Account>('AccountService/GetAccount'),
  devices: () => rpc<{ devices: Device[] }>('AccountService/ListDevices').then((r) => r.devices),
  revokeDevice: (deviceId: string) => rpc<{ revoked: boolean }>('AccountService/RevokeDevice', { deviceId }),
}
