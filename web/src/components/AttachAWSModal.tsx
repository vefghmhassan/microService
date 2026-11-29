import { useState } from 'react'
import { Alert, App, Button, Form, Input, Modal, Select } from 'antd'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { get, post } from '../api/client'
import { keys, useLocations, useProviders, useRegions } from '../api/hooks'
import type { AWSInstance, Server } from '../api/types'
import { isAWSProvider } from '../lib/aws'

interface AttachValues {
  account_id: number
  region: string
  identity: string
  location_id?: number
  name?: string
  ssh_user: string
  ssh_private_key: string
  ssh_host_fingerprint: string
  panel_url: string
  panel_token: string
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
  const close = () => {
    form.resetFields()
    onClose()
  }
  const attach = async () => {
    const values = await form.validateFields().catch(() => undefined)
    if (!values || !selected || submitting) return
    setSubmitting(true)
    try {
      const server = await post<Server>('/servers/attach-aws', { ...values, ref: selected.ref })
      await queryClient.invalidateQueries({ queryKey: keys.servers })
      await queryClient.invalidateQueries({ queryKey: keys.providers })
      message.success('سرور AWS متصل شد')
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
      cancelButtonProps={{ disabled: submitting }} okButtonProps={{ disabled: !selected }}
    >
      {!awsAccounts.length && !accounts.isLoading && (
        <Alert type="info" showIcon title="ابتدا یک حساب فعال EC2 یا Lightsail اضافه کنید."
          action={<Link to="/providers">ارائه‌دهنده‌ها</Link>} style={{ marginBottom: 16 }} />
      )}
      <Form form={form} layout="vertical" disabled={submitting} initialValues={{ ssh_user: 'ubuntu' }}>
        <Form.Item name="account_id" label="حساب AWS" rules={[{ required: true }]}>
          <Select loading={accounts.isLoading} options={awsAccounts.map((a) => ({ value: a.id, label: a.name }))}
            onChange={() => form.resetFields(['region', 'identity', 'location_id'])} />
        </Form.Item>
        <Form.Item name="region" label="Region" rules={[{ required: true }]}>
          <Select disabled={!account} loading={regions.isFetching} status={regions.isError ? 'error' : undefined}
            options={regions.data?.map((r) => ({ value: r.id, label: r.id === r.name ? r.id : `${r.name} · ${r.id}` }))}
            showSearch={{ optionFilterProp: 'label' }} onChange={() => form.resetFields(['identity', 'location_id'])} />
        </Form.Item>
        {regions.error && <Alert type="error" showIcon title={regions.error.message}
          action={<Button size="small" onClick={() => regions.refetch()}>تلاش دوباره</Button>} />}
        <Form.Item name="identity" label="Instance" rules={[{ required: true }]}>
          <Select disabled={!region} loading={instances.isFetching} showSearch={{ optionFilterProp: 'label' }}
            options={instances.data?.map((i) => ({
              value: i.identity || i.ref,
              label: [i.name, i.ipv4, i.issue || i.status].filter(Boolean).join(' · '),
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
            <Form.Item name="ssh_user" label="کاربر SSH" rules={[{ required: true }]}><Input dir="ltr" /></Form.Item>
            <Form.Item name="ssh_host_fingerprint" label="اثر انگشت SHA256 میزبان SSH" rules={[{ required: true, pattern: /^SHA256:[A-Za-z0-9+/]{43}$/ }]}
              tooltip="اثر انگشت را از خود سرور یا از یک مسیر مورد اعتماد دریافت کنید.">
              <Input dir="ltr" placeholder="SHA256:…" />
            </Form.Item>
            <Form.Item name="ssh_private_key" label="کلید خصوصی SSH (PEM یا OpenSSH)" rules={[{ required: true }]}>
              <Input.TextArea dir="ltr" autoComplete="off" spellCheck={false} rows={3} maxLength={32768} />
            </Form.Item>
            <Form.Item name="panel_url" label="آدرس داخلی 3x-ui" rules={[{ required: true, type: 'url' }]}>
              <Input dir="ltr" placeholder="http://127.0.0.1:2053/panel/" />
            </Form.Item>
            <Form.Item name="panel_token" label="توکن API پنل 3x-ui" rules={[{ required: true }]}>
              <Input.Password dir="ltr" autoComplete="off" />
            </Form.Item>
          </>
        )}
      </Form>
    </Modal>
  )
}
