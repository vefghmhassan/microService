import type { Server } from '../api/types'

export const isAWSProvider = (type?: string) => type === 'aws_ec2' || type === 'aws_lightsail'
export const isAWSServer = (server: Pick<Server, 'provider_account'>) => isAWSProvider(server.provider_account?.type)
export const awsPanelAvailable = (server: Server) =>
  !isAWSServer(server) || (server.provider_account?.enabled !== false && ['active', 'filtered'].includes(server.status))
