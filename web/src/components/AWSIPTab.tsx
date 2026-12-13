import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Alert, Button, Card, Descriptions, Flex, Input, Modal, Skeleton, Space, Table, Tag, Tooltip } from 'antd'
import { ReloadOutlined } from '@ant-design/icons'
import { get, keys, post, useAction } from '../api/hooks'
import type { AWSIP, AWSIPInventory, Job } from '../api/types'
import { CopyText } from './CopyText'
import { useOpenJob } from './JobViewer'

export function AWSIPTab({ id, active, lightsail }: { id: number; active: boolean; lightsail: boolean }) {
  const [selected, setSelected] = useState<{ ip: AWSIP; inventory: AWSIPInventory; accountScoped: boolean }>()
  const [confirmAddress, setConfirmAddress] = useState('')
  const openJob = useOpenJob()
  const key = keys.awsIPs(id)
  const path = `/servers/${id}/aws-ips`
  const query = useQuery({ queryKey: key, queryFn: () => get<AWSIPInventory>(path), enabled: active, retry: false })
  const action = useAction(
    ({ ip, checkOnly, accountScoped, typedAddress }: { ip: AWSIP; checkOnly: boolean; accountScoped: boolean; typedAddress?: string }) =>
      post<Job>(`${path}/release`, {
        id: ip.id, address: ip.address, name: ip.name, confirm: !checkOnly, check_only: checkOnly,
        account_scoped: accountScoped, confirm_address: typedAddress,
      }),
    {
      success: 'کار در صف قرار گرفت',
      invalidate: [key, ['jobs']],
      onSuccess: (job) => {
        setSelected(undefined)
        openJob(job.id)
      },
    },
  )
  const inventory = query.data
  if (query.isError) {
    return <Alert showIcon type="error" title="خواندن موجودی AWS انجام نشد" description={query.error.message}
      action={<Button loading={query.isFetching} onClick={() => query.refetch()}>خواندن دوباره</Button>} />
  }
  if (!inventory) return <Skeleton active />

  const columns = [
    { title: 'آدرس', key: 'address', render: (_: unknown, ip: AWSIP) => <CopyText text={ip.address} /> },
    { title: 'نام یا شناسه', key: 'name', render: (_: unknown, ip: AWSIP) => <bdi>{ip.name || '—'}</bdi> },
    { title: 'Region', key: 'region', render: () => <bdi>{inventory.region}</bdi> },
    {
      title: 'وضعیت در AWS', key: 'status', render: (_: unknown, ip: AWSIP) =>
        <Tag color={ip.status === 'attached' ? 'green' : 'default'}>{ip.status === 'attached' ? 'متصل' : 'رزروشده و جداشده'}</Tag>,
    },
  ]
  const releaseColumn = (accountScoped: boolean) => ({
    title: 'عملیات', key: 'release', render: (_: unknown, ip: AWSIP) => {
      if (ip.blocked_reason) return <Tooltip title={ip.blocked_reason}><span>مسدود</span></Tooltip>
      if (ip.release_pending) {
        return <Button size="small" loading={action.isPending} onClick={() => action.mutate({ ip, accountScoped, checkOnly: true })}>بررسی نتیجه</Button>
      }
      if (!ip.can_release) return '—'
      return <Button size="small" danger disabled={action.isPending} onClick={() => {
        setConfirmAddress('')
        setSelected({ ip, inventory, accountScoped })
      }}>آزادسازی</Button>
    },
  })
  const table = (ips: AWSIP[], actions = false, accountScoped = false) => <Table<AWSIP>
    size="small" rowKey="id" dataSource={ips} columns={actions ? [...columns, releaseColumn(accountScoped)] : columns}
    locale={{ emptyText: 'آدرسی در این فهرست وجود ندارد' }} pagination={ips.length > 10 ? { pageSize: 10 } : false} scroll={{ x: 550 }}
  />

  return (
    <Flex vertical gap={16}>
      <Card title="موجودی IP در AWS" extra={<Button icon={<ReloadOutlined />} loading={query.isFetching} onClick={() => query.refetch()}>به‌روزرسانی</Button>}>
        <Descriptions size="small" column={{ xs: 1, sm: 2, lg: 3 }} items={[
          { key: 'current', label: 'IPv4 فعلی', children: inventory.current_ipv4 ? <CopyText text={inventory.current_ipv4} /> : 'بدون IPv4 عمومی' },
          { key: 'region', label: 'Region', children: <bdi>{inventory.region}</bdi> },
          { key: 'account', label: 'حساب AWS', children: <Space wrap>{inventory.account_name}<bdi>{inventory.aws_account_id}</bdi></Space> },
        ]} />
      </Card>
      <Card title="IPهای رزروشدهٔ متصل به سرور">{table(inventory.attached_ips)}</Card>
      <Card title={`IPهای جداشدهٔ این سرور (${inventory.detached_ips.length.toLocaleString('fa-IR')})`}>
        {table(inventory.detached_ips, lightsail)}
      </Card>
      <Card title="IPهای حساب با سرور نامشخص">{table(inventory.account_detached_ips, lightsail, true)}</Card>
      {selected && <Modal
        open title="آزادسازی Static IP" okText="آزادسازی IP" cancelText="انصراف"
        okButtonProps={{ danger: true, disabled: selected.accountScoped && confirmAddress !== selected.ip.address }}
        confirmLoading={action.isPending} closable={!action.isPending}
        mask={{ closable: !action.isPending }} keyboard={!action.isPending}
        cancelButtonProps={{ disabled: action.isPending }}
        onCancel={() => setSelected(undefined)} onOk={() => {
          if (!selected.accountScoped || confirmAddress === selected.ip.address) {
            action.mutate({ ip: selected.ip, checkOnly: false, accountScoped: selected.accountScoped, typedAddress: confirmAddress })
          }
        }}
      >
        <Descriptions size="small" column={1} items={[
          { key: 'ip', label: 'آدرس', children: <bdi>{selected.ip.address}</bdi> },
          { key: 'account', label: 'حساب AWS', children: <Space wrap>{selected.inventory.account_name}<bdi>{selected.inventory.aws_account_id}</bdi></Space> },
          { key: 'region', label: 'Region', children: <bdi>{selected.inventory.region}</bdi> },
        ]} />
        <Alert type="warning" showIcon title="این آدرس به AWS برمی‌گردد و ممکن است دیگر قابل بازیابی نباشد." />
        {selected.accountScoped && <Flex vertical gap={6} style={{ marginTop: 12 }}>
          <label htmlFor="aws-ip-confirm-address">اگر این آدرس در DNS یا کانفیگ دیگری استفاده نمی‌شود، IPv4 دقیق را برای تأیید وارد کن.</label>
          <Input id="aws-ip-confirm-address" dir="ltr" inputMode="decimal" autoComplete="off" disabled={action.isPending}
            value={confirmAddress} onChange={(event) => setConfirmAddress(event.target.value)} />
        </Flex>}
      </Modal>}
    </Flex>
  )
}
