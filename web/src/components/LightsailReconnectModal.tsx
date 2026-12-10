import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Alert, Button, Flex, Form, Modal, Select, Typography } from 'antd'
import { get, keys, serverAction, useAction } from '../api/hooks'
import type { AWSInstance, Job, Server } from '../api/types'

export function LightsailReconnectModal({ server, onClose, onJob }: {
  server: Server
  onClose: () => void
  onJob: (job: Job) => void
}) {
  const [identity, setIdentity] = useState<string>()
  const instances = useQuery({
    queryKey: ['lightsail-reconnect-instances', server.id, server.provider_account_id, server.region],
    queryFn: () => get<AWSInstance[]>(`/providers/${server.provider_account_id}/instances?region=${encodeURIComponent(server.region)}`),
    refetchOnMount: 'always',
    retry: false,
  })
  const selected = instances.data?.find((instance) => instance.identity === identity)
  const reconnect = useAction((instance: AWSInstance) => serverAction(server.id, 'lightsail-reconnect', {
    ref: instance.ref,
    identity: instance.identity,
  }), {
    success: 'اتصال دوباره در صف بررسی قرار گرفت',
    invalidate: [keys.servers, ['jobs']],
    onSuccess: (job) => {
      onClose()
      onJob(job)
    },
  })
  const canSubmit = selected && canConnect(selected) && !instances.isFetching && !instances.isError

  return (
    <Modal open title="اتصال دوباره از AWS" okText="بررسی و اتصال" cancelText="انصراف"
      onCancel={onClose} onOk={() => { if (canSubmit) reconnect.mutate(selected) }}
      confirmLoading={reconnect.isPending} closable={!reconnect.isPending} mask={{ closable: !reconnect.isPending }}
      keyboard={!reconnect.isPending} cancelButtonProps={{ disabled: reconnect.isPending }}
      okButtonProps={{ disabled: !canSubmit || reconnect.isPending }}>
      <Flex vertical gap={12}>
        <Typography.Text>
          نمونه را انتخاب کنید تا پنل IP فعلی آن را از Lightsail بخواند و اتصال 3x-ui را با کلید SSH ذخیره‌شده بررسی کند.
        </Typography.Text>
        <Typography.Text type="secondary">
          {server.provider_account?.name} · <bdi>{server.region}</bdi> · IP ثبت‌شده <bdi>{server.ipv4 || '—'}</bdi>
        </Typography.Text>
        <Form layout="vertical">
          <Form.Item label="نمونهٔ Lightsail" htmlFor="lightsail-reconnect-instance" style={{ marginBottom: 0 }}>
            <Select id="lightsail-reconnect-instance" value={identity} onChange={(value) => {
              setIdentity(value)
              reconnect.reset()
            }}
              loading={instances.isFetching} disabled={instances.isPending || instances.isError || reconnect.isPending}
              placeholder="نام یا IP نمونه" showSearch={{ optionFilterProp: 'label' }}
              notFoundContent="نمونه‌ای در این منطقه پیدا نشد"
              options={instances.data?.map((instance) => ({
                value: instance.identity || instance.ref,
                disabled: !canConnect(instance),
                label: [
                  instance.name, instance.ipv4,
                  instance.ref === server.provider_ref && 'نام ثبت‌شده در پنل',
                  instance.status !== 'running' && instance.status,
                  instance.issue,
                ].filter(Boolean).join(' · '),
              }))} />
          </Form.Item>
        </Form>
        {instances.error && <Alert showIcon type="error" title="خواندن نمونه‌های AWS ناموفق بود"
          description={instances.error.message} action={<Button size="small" loading={instances.isFetching}
            onClick={() => instances.refetch()}>تلاش دوباره</Button>} />}
        {selected && selected.ref !== server.provider_ref && <Alert showIcon type="warning"
          title="پس از تأیید اتصال، نمونهٔ AWS این سرور در پنل به نمونهٔ انتخاب‌شده تغییر می‌کند." />}
        {reconnect.error && <Alert showIcon type="error" title={reconnect.error.message} />}
      </Flex>
    </Modal>
  )
}

function canConnect(instance: AWSInstance) {
  return !!instance.identity && !!instance.ipv4 && instance.status === 'running' && !instance.issue
}
