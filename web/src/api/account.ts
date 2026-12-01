import { rpc } from './client'
import type { Account, Device, DeviceAuthInfo } from './types'

export const accountApi = {
  get: () => rpc<Account>('AccountService/GetAccount'),
  devices: () => rpc<{ devices: Device[] }>('AccountService/ListDevices').then((r) => r.devices),
  revokeDevice: (deviceId: string) => rpc<{ revoked: boolean }>('AccountService/RevokeDevice', { deviceId }),
  /** The device asking for access with a user code (design.md §9.2). */
  deviceAuth: (userCode: string) => rpc<DeviceAuthInfo>('AccountService/GetDeviceAuth', { userCode }),
  answerDeviceAuth: (userCode: string, approve: boolean) =>
    rpc<object>('AccountService/ApproveDeviceAuth', { userCode, approve }),
}
