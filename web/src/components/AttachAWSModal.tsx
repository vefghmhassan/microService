import { useState } from 'react'
import { Alert, App, Button, Form, Input, Modal, Select } from 'antd'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { get, post } from '../api/client'
import { keys, useLocations, useProviders, useRegions } from '../api/hooks'
import type { AWSInstance, Server } from '../api/types'
import { isAWSProvider } from '../lib/aws'
import { AWSSSHFields, awsCredentialsUseHTTPS, readAWSSSHValues } from './AWSSSHFields'
import type { AWSSSHValues } from './AWSSSHFields'

interface AttachValues extends AWSSSHValues {
  account_id: number
  region: string
  identity: string
  location_id?: number
  name?: string
}

export function AttachAWSModal({ open, onClose, onAttached }: {
  open: boolean
  onClose: () => void
  onAttached: (server: Server) => void
}) {
  const [form] = Form.useForm<AttachValues>()
  const { message } = App.useApp()
  const queryClient = useQueryClient()
  const [submitting, setSubmitting] = useState(false)
  const accounts = useProviders()
  const locations = useLocations()
  const account = Form.useWatch('account_id', form)
  const region = Form.useWatch('region', form)
  const identity = Form.useWatch('identity', form)
  const regions = useRegions(open ? account : undefined)
  const instances = useQuery({
    queryKey: ['aws-instances', account, region],
    queryFn: () => get<AWSInstance[]>(`/providers/${account}/instances?region=${encodeURIComponent(region)}`),
    enabled: open && !!account && !!region,
  })
  const awsAccounts = accounts.data?.filter((a) => a.enabled && isAWSProvider(a.type)) ?? []
  const selected = instances.data?.find((i) => i.identity === identity)
  const resetCredentials = () => form.resetFields(['ssh_private_key', 'ssh_host_fingerprint', 'panel_url', 'panel_token'])
  const close = () => {
    form.resetFields()
    onClose()
  }
  const attach = async () => {
    const values = await form.validateFields().catch(() => undefined)
    if (!values || !selected || submitting || !awsCredentialsUseHTTPS()) return
    setSubmitting(true)
    try {
      const server = await post<Server>('/servers/attach-aws', { ...await readAWSSSHValues(values), ref: selected.ref })
      await queryClient.invalidateQueries({ queryKey: keys.servers })
      await queryClient.invalidateQueries({ queryKey: keys.providers })
      message.success(server.status === 'stopped' ? 'سرور ثبت شد. راه‌اندازی بعد از روشن‌کردن شروع می‌شود' : 'راه‌اندازی سرور AWS در صف قرار گرفت')
      close()
      onAttached(server)
    } catch (error) {
      message.error(error instanceof Error ? error.message : 'اتصال سرور ناموفق بود')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Modal open={open} title="اتصال سرور موجود AWS" okText="اتصال سرور" cancelText="انصراف"
      onCancel={close} onOk={attach} confirmLoading={submitting} closable={!submitting} mask={{ closable: !submitting }}
      cancelButtonProps={{ disabled: submitting }} okButtonProps={{ disabled: !selected || !awsCredentialsUseHTTPS() }}
    >
      {!awsAccounts.length && !accounts.isLoading && (
        <Alert type="info" showIcon title="ابتدا یک حساب فعال EC2 یا Lightsail اضافه کنید."
          action={<Link to="/providers">ارائه‌دهنده‌ها</Link>} style={{ marginBottom: 16 }} />
      )}
      <Form form={form} layout="vertical" disabled={submitting} initialValues={{ ssh_user: 'ubuntu' }}>
        <Form.Item name="account_id" label="حساب AWS" rules={[{ required: true }]}>
          <Select loading={accounts.isLoading} options={awsAccounts.map((a) => ({ value: a.id, label: a.name }))}
            onChange={() => { form.resetFields(['region', 'identity', 'location_id']); resetCredentials() }} />
        </Form.Item>
        <Form.Item name="region" label="Region" rules={[{ required: true }]}>
          <Select disabled={!account} loading={regions.isFetching} status={regions.isError ? 'error' : undefined}
            options={regions.data?.map((r) => ({ value: r.id, label: r.id === r.name ? r.id : `${r.name} · ${r.id}` }))}
            showSearch={{ optionFilterProp: 'label' }} onChange={() => { form.resetFields(['identity', 'location_id']); resetCredentials() }} />
        </Form.Item>
        {regions.error && <Alert type="error" showIcon title={regions.error.message}
          action={<Button size="small" onClick={() => regions.refetch()}>تلاش دوباره</Button>} />}
        <Form.Item name="identity" label="Instance" rules={[{ required: true }]}>
          <Select disabled={!region} loading={instances.isFetching} showSearch={{ optionFilterProp: 'label' }} onChange={resetCredentials}
            options={instances.data?.map((i) => ({
              value: i.identity || i.ref,
              label: [i.name, i.ipv4, i.static_ipv4 && 'Static IPv4', i.issue || i.status].filter(Boolean).join(' · '),
              disabled: !i.identity || !!i.issue || !['running', 'stopped'].includes(i.status),
            }))} />
        </Form.Item>
        {instances.error && <Alert type="error" showIcon title={instances.error.message}
          action={<Button size="small" onClick={() => instances.refetch()}>تلاش دوباره</Button>} />}
        {selected && (
          <>
            <Form.Item name="location_id" label="لوکیشن (اختیاری)">
              <Select allowClear options={locations.data?.filter((l) => l.enabled && l.provider_account_id === account && l.region === region)
                .map((l) => ({ value: l.id, label: [l.region, l.country, l.note].filter(Boolean).join(' · ') }))} />
            </Form.Item>
            <Form.Item name="name" label="نام در پنل (اختیاری)"><Input maxLength={100} placeholder={selected.name} /></Form.Item>
            <AWSSSHFields advanced disabled={submitting} />
          </>
        )}
      </Form>
    </Modal>
  )
}
