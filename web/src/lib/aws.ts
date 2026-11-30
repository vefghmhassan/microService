import type { ProviderAccount, Server } from '../api/types'

export const isAWSProvider = (type?: string) => type === 'aws_ec2' || type === 'aws_lightsail'
export const usesLightsailStaticIP = (account?: Pick<ProviderAccount, 'type' | 'lightsail_static_ip_rotation'>) =>
  account?.type === 'aws_lightsail' && account.lightsail_static_ip_rotation === true
export const isAWSServer = (server: Pick<Server, 'provider_account'>) => isAWSProvider(server.provider_account?.type)
export const awsPanelAvailable = (server: Server) =>
  !isAWSServer(server) || (server.provider_account?.enabled !== false && ['active', 'filtered'].includes(server.status))
