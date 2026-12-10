import { useState } from 'react'
import { Alert, Button, Segmented, Table, Typography } from 'antd'
import { CaretRightOutlined, StopOutlined } from '@ant-design/icons'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { get, keys, put, useAction, useJobs } from '../api/hooks'
import type { Job } from '../api/types'
import { ConfirmButton } from '../components/ConfirmButton'
import { PageHeader } from '../components/PageHeader'
import { StatusTag } from '../components/StatusTag'
import { useOpenJob } from '../components/JobViewer'
import { jobKind, jobStatus } from '../lib/labels'
import { duration, fmtDate } from '../lib/format'

type SyncControl = { paused: boolean }
const syncControlKey = ['jobs', 'sync-control'] as const

export function Jobs() {
  const [status, setStatus] = useState('')
  const { data, isLoading } = useJobs(`limit=200${status ? `&status=${status}` : ''}`)
  const openJob = useOpenJob()
  const queryClient = useQueryClient()
  const { data: syncControl, isError: syncControlError } = useQuery({
    queryKey: syncControlKey, queryFn: () => get<SyncControl>('/jobs/sync-control'),
  })
  const pauseSync = useAction(() => put<SyncControl>('/jobs/sync-control', { paused: true }), {
    success: 'درخواست توقف همگام‌سازی ثبت شد', invalidate: [['jobs'], keys.dashboard],
    onSuccess: (next) => queryClient.setQueryData(syncControlKey, next),
  })
  const resumeSync = useAction(() => put<SyncControl>('/jobs/sync-control', { paused: false }), {
    success: 'همگام‌سازی دوباره فعال شد', invalidate: [['jobs'], keys.dashboard],
    onSuccess: (next) => queryClient.setQueryData(syncControlKey, next),
  })
  const syncButton = syncControl?.paused ? (
    <Button icon={<CaretRightOutlined />} loading={resumeSync.isPending || pauseSync.isPending}
      onClick={() => resumeSync.mutate()}>ادامهٔ همگام‌سازی</Button>
  ) : (
    <ConfirmButton danger icon={<StopOutlined />} disabled={!syncControl} loading={pauseSync.isPending || resumeSync.isPending}
      confirm="جاب‌های همگام‌سازی در صف و در حال اجرا لغو شوند و ایجاد جاب‌های جدید متوقف شود؟"
      onConfirm={() => pauseSync.mutate()}>توقف همگام‌سازی</ConfirmButton>
  )
  return (
    <>
      <PageHeader title="کارها" subtitle="همه عملیات پس‌زمینه با لاگ زنده" extra={syncButton} />
      {syncControl?.paused && (
        <Alert type="warning" style={{ marginBottom: 12 }} showIcon message="همگام‌سازی متوقف است"
          description="برای فعال شدن دوبارهٔ سینک ادز، کانفیگ‌های هوشمند، balancer و تمپلیت، «ادامهٔ همگام‌سازی» را بزنید." />
      )}
      {syncControlError && (
        <Alert type="error" style={{ marginBottom: 12 }} showIcon message="وضعیت توقف همگام‌سازی دریافت نشد" />
      )}
      <Segmented
        style={{ marginBottom: 12 }}
        value={status}
        onChange={(v) => setStatus(String(v))}
        options={[{ label: 'همه', value: '' }, ...Object.entries(jobStatus).map(([value, v]) => ({ label: v.label, value }))]}
      />
      <Table<Job>
        loading={isLoading} rowKey="id" size="small" dataSource={data} scroll={{ x: 760 }}
        onRow={(j) => ({ onClick: () => openJob(j.id), style: { cursor: 'pointer' } })}
        columns={[
          { title: '#', dataIndex: 'id', width: 70 },
          { title: 'نوع', dataIndex: 'kind', render: (k: string) => jobKind[k] ?? k },
          { title: 'سرور', dataIndex: 'server_id', render: (s: number | null) => s ?? '—' },
          { title: 'وضعیت', dataIndex: 'status', render: (s: string) => <StatusTag map={jobStatus} value={s} /> },
          { title: 'مرحله / خطا', render: (_, j) => j.error ? <Typography.Text type="danger" ellipsis style={{ maxWidth: 260 }}>{j.error}</Typography.Text> : j.step },
          { title: 'منبع', dataIndex: 'source' },
          { title: 'زمان', dataIndex: 'created_at', render: fmtDate },
          { title: 'مدت', render: (_, j) => duration(j.started_at, j.finished_at) },
        ]}
      />
    </>
  )
}
