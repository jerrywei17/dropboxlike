import { rpc } from './client'

export const authApi = {
  register: (email: string, password: string) =>
    rpc<{ userId: string; rootNsId: string }>('AuthService/Register', { email, password }, { anonymous: true }),
}
